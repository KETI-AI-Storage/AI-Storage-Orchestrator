// Package operatorfacade 는 queue_contention 이동의 판단 근거 기록과 storage_wait_ratio 전후 효과 판정을 담당한다.
//
// Author: 미정 <미정>
// Created: 2026-11-04
//
// 스토리지 진단 원인(queue_contention) 근거 기록과 storage_wait_ratio 전후 효과 판정.
//
// 흐름: policy engine 이 [P7] 진단으로 queue_contention 을 판정 → Migration ActionPlan(parameters 에
// trigger_cause·trigger_evidence·before_storage_wait_samples) → 이동 → 이동된 파드의 storage_wait_ratio 로 재평가.
//   - 근거 기록은 항상 켜져 있다(키가 없으면 아무것도 하지 않음).
//   - 효과 판정은 STORAGE_DIAG_EFFECT_ENABLED=true 일 때만(기본 false → 기존 동작 그대로).
//
// 값 날조 없음: before 표본이 없거나 이동 뒤 실측 표본이 없으면 unverified + 사유.
package operatorfacade

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

const (
	// policy engine 이 보내는 plan.parameters 키(이름 변경 금지).
	paramTriggerCause             = "trigger_cause"
	paramTriggerEvidence          = "trigger_evidence"
	paramBeforeStorageWaitSamples = "before_storage_wait_samples"
	triggerCauseQueueContention   = "queue_contention"

	storageVerdictImproved    = "improved"
	storageVerdictNotImproved = "not_improved"

	defaultStorageDiagWindow      = 300 * time.Second
	defaultStorageDiagImprovement = 0.10
	defaultStorageDiagIngestGrace = 15 * time.Second
)

// StorageDiagEffectConfig 는 storage_wait_ratio 효과 판정 설정이다. 0 값(Enabled=false)이면 판정하지 않는다.
type StorageDiagEffectConfig struct {
	Enabled bool
	// Window 는 이동 완료 뒤 after 표본을 모으는 구간 길이다.
	Window time.Duration
	// MinImprovement 는 개선 판정 기준(after_mean <= before_mean × (1 − MinImprovement))이다.
	MinImprovement float64
	// IngestGrace 는 구간 끝 표본(사이드카가 구간 끝에 보냄)이 저장될 때까지 더 기다리는 시간이다. 표본 선택 범위는 늘리지 않는다.
	IngestGrace time.Duration
}

// StorageDiagEffectConfigFromEnv 는 STORAGE_DIAG_EFFECT_* 환경변수로 설정을 읽는다(잘못된 값은 기본값).
func StorageDiagEffectConfigFromEnv() StorageDiagEffectConfig {
	c := StorageDiagEffectConfig{
		Enabled:        strings.EqualFold(strings.TrimSpace(os.Getenv("STORAGE_DIAG_EFFECT_ENABLED")), "true"),
		Window:         defaultStorageDiagWindow,
		MinImprovement: defaultStorageDiagImprovement,
		IngestGrace:    defaultStorageDiagIngestGrace,
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("STORAGE_DIAG_EFFECT_WINDOW_SECONDS")), 64); err == nil && v > 0 {
		c.Window = time.Duration(v * float64(time.Second))
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("STORAGE_DIAG_EFFECT_MIN_IMPROVEMENT")), 64); err == nil && v >= 0 && v < 1 {
		c.MinImprovement = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("STORAGE_DIAG_EFFECT_INGEST_GRACE_SECONDS")), 64); err == nil && v >= 0 {
		c.IngestGrace = time.Duration(v * float64(time.Second))
	}
	return c
}

// recordTriggerEvidence 는 plan 의 진단 근거(trigger_cause 가 있을 때만)를 결과에 그대로 복사한다.
func recordTriggerEvidence(plan *types.ActionPlanV1, result *types.ActionResultV1) {
	if plan == nil || result == nil || stringParameter(plan.Parameters, paramTriggerCause) == "" {
		return
	}
	if result.Result == nil {
		result.Result = map[string]interface{}{}
	}
	for _, key := range []string{paramTriggerCause, paramTriggerEvidence, paramBeforeStorageWaitSamples} {
		if value, ok := plan.Parameters[key]; ok {
			result.Result[key] = value
		}
	}
}

// triggerLogLine 은 [P7] 접수 줄 본문이다(trigger_cause 가 없으면 빈 문자열). 없는 근거는 unavailable 로 적는다.
func triggerLogLine(plan *types.ActionPlanV1) string {
	if plan == nil {
		return ""
	}
	cause := stringParameter(plan.Parameters, paramTriggerCause)
	if cause == "" {
		return ""
	}
	ev, _ := plan.Parameters[paramTriggerEvidence].(map[string]interface{})
	num := func(key string) string {
		if v, ok := floatParameter(ev, key); ok {
			return fmtNum(v)
		}
		return "unavailable"
	}
	met := []string{}
	if list, ok := ev["met_conditions"].([]interface{}); ok {
		for _, item := range list {
			m, _ := item.(map[string]interface{})
			name, _ := m["name"].(string)
			if name == "" {
				continue
			}
			v, okV := floatParameter(m, "value")
			th, okT := floatParameter(m, "threshold")
			if okV && okT {
				met = append(met, fmt.Sprintf("%s(%s>=%s)", name, fmtNum(v), fmtNum(th)))
			} else {
				met = append(met, name+"(unavailable)")
			}
		}
	}
	detections := []string{}
	if list, ok := ev["detections"].([]interface{}); ok {
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				detections = append(detections, s)
			}
		}
	}
	orUnavailable := func(parts []string) string {
		if len(parts) == 0 {
			return "unavailable"
		}
		return strings.Join(parts, ",")
	}
	samples, invalid, present := beforeStorageWaitSamples(plan)
	before := "unavailable"
	if present {
		before = strconv.Itoa(len(samples))
		if invalid > 0 {
			before += fmt.Sprintf("(invalid=%d)", invalid)
		}
	}
	rule, _ := ev["rule"].(string)
	version, _ := ev["rules_version"].(string)
	return fmt.Sprintf("trigger cause=%s storage_wait_ratio=%s threshold=%s met=%s detections=%s before_samples=%s rule=%s rules_version=%s",
		cause, num("storage_wait_ratio"), num("threshold"), orUnavailable(met), orUnavailable(detections), before, orDash(rule), orDash(version))
}

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// beforeStorageWaitSamples 는 plan 의 이동 전 표본을 읽는다(JSON 왕복 뒤 []interface{} 도 허용). 숫자가 아니거나
// 음수·NaN 인 항목은 버리고 개수만 센다. present 는 키 존재 여부다.
func beforeStorageWaitSamples(plan *types.ActionPlanV1) (samples []float64, invalid int, present bool) {
	if plan == nil || plan.Parameters == nil {
		return nil, 0, false
	}
	raw, ok := plan.Parameters[paramBeforeStorageWaitSamples]
	if !ok || raw == nil {
		return nil, 0, false
	}
	accept := func(v float64) {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			invalid++
			return
		}
		samples = append(samples, v)
	}
	switch list := raw.(type) {
	case []float64:
		for _, v := range list {
			accept(v)
		}
	case []interface{}:
		for _, item := range list {
			switch v := item.(type) {
			case float64:
				accept(v)
			case int:
				accept(float64(v))
			case json.Number:
				if f, err := v.Float64(); err == nil {
					accept(f)
				} else {
					invalid++
				}
			default:
				invalid++
			}
		}
	default:
		invalid++
	}
	return samples, invalid, true
}

// storageEffectApplies 는 이 plan 에 storage_wait 효과 판정을 할지다.
func (s MigrationClosedLoop) storageEffectApplies(plan *types.ActionPlanV1) bool {
	return s.StorageDiagEffect.Enabled && plan != nil && stringParameter(plan.Parameters, paramTriggerCause) == triggerCauseQueueContention
}

// storageEffectBudget 는 효과 판정을 위해 더 기다리는 최대 시간이다(판정 대상이 아니면 0 → 기존 예산 그대로).
func (s MigrationClosedLoop) storageEffectBudget(plan *types.ActionPlanV1) time.Duration {
	if !s.storageEffectApplies(plan) {
		return 0
	}
	return s.storageDiagWindow() + s.StorageDiagEffect.IngestGrace
}

func (s MigrationClosedLoop) storageDiagWindow() time.Duration {
	if s.StorageDiagEffect.Window > 0 {
		return s.StorageDiagEffect.Window
	}
	return defaultStorageDiagWindow
}

// storageWaitEffect 는 판정 결과다. Fields 는 ActionResult.Result 에 그대로 싣는다.
type storageWaitEffect struct {
	Verdict string
	Reason  string
	Fields  map[string]interface{}
}

// measuredStorageWait 는 실측(available + measured, stale 아님, 값 있음)인 storage_wait_ratio 만 돌려준다.
func measuredStorageWait(snap *types.StorageSnapshotV1) (float64, bool) {
	m := snap.Metrics.StorageWaitRatio
	if m.Availability != "available" || m.Quality != "measured" || m.Stale || m.Value == nil || math.IsNaN(*m.Value) {
		return 0, false
	}
	return *m.Value, true
}

// judgeStorageWaitEffect 는 이동 완료(movedAt) 뒤 Window 를 기다린 다음, 같은 trace 의 이동된 파드(대상 노드)
// 스냅샷 중 구간 끝이 (movedAt, movedAt+Window] 인 실측 storage_wait_ratio 와 plan 의 이동 전 표본을 같은 길이로 비교한다.
func (s MigrationClosedLoop) judgeStorageWaitEffect(ctx context.Context, plan *types.ActionPlanV1, movedAt time.Time) storageWaitEffect {
	window := s.storageDiagWindow()
	minImp := s.StorageDiagEffect.MinImprovement
	if minImp <= 0 || minImp >= 1 {
		minImp = defaultStorageDiagImprovement
	}
	windowEnd := movedAt.Add(window)
	target := strings.TrimSpace(plan.Target.NodeName)
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	f := map[string]interface{}{
		"verification_basis":           "storage_wait_ratio",
		"source_node":                  sourceNode(plan),
		"target_node":                  target,
		"storage_wait_min_improvement": minImp,
		"storage_wait_effect_window": map[string]interface{}{
			"start": movedAt.UTC().Format(time.RFC3339Nano), "end": windowEnd.UTC().Format(time.RFC3339Nano), "seconds": window.Seconds(),
		},
	}
	out := storageWaitEffect{Fields: f}
	unverified := func(reason string) storageWaitEffect {
		out.Verdict, out.Reason = types.VerificationUnverified, reason
		f["storage_wait_verdict"], f["storage_wait_verdict_reason"] = out.Verdict, reason
		return out
	}

	// 이동 전 표본: 시각이 없으므로 구간 경계는 기록하지 못한다(사유 기록).
	before, invalid, present := beforeStorageWaitSamples(plan)
	f["storage_wait_n_before_available"] = len(before)
	if invalid > 0 {
		f["storage_wait_before_invalid"] = invalid
	}
	beforeWindow := map[string]interface{}{"availability": "unavailable",
		"reason": "before_storage_wait_samples carry no timestamps (policy engine: per-60s windows up to 300 s before the trigger)"}
	if ev, ok := plan.Parameters[paramTriggerEvidence].(map[string]interface{}); ok {
		if list, ok := ev["detections"].([]interface{}); ok && len(list) > 0 {
			beforeWindow["trigger_last_detection"] = list[len(list)-1]
		}
	}
	f["storage_wait_before_window"] = beforeWindow

	// 효과 구간 끝(+저장 유예)까지 기다린다.
	if wait := windowEnd.Add(s.StorageDiagEffect.IngestGrace).Sub(s.now()); wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	if migrated == "" {
		return unverified("migrated pod name is unknown; after storage_wait_ratio cannot be matched to the workload")
	}
	hs, ok := s.Snapshots.(snapshotHistory)
	if !ok || strings.TrimSpace(plan.TraceID) == "" {
		return unverified("snapshot history by trace is not available")
	}
	hist, err := hs.ListByTrace(ctx, plan.TraceID)
	if err != nil {
		return unverified("snapshot history read failed: " + err.Error())
	}
	seen := map[string]*types.StorageSnapshotV1{}
	notMeasured := 0
	for _, h := range hist {
		if h == nil || !snapshotOfPod(h, plan.Target.Namespace, migrated, "") || (target != "" && h.Node != target) ||
			!h.CollectedAt.After(movedAt) || h.CollectedAt.After(windowEnd) {
			continue
		}
		if prev, dup := seen[h.SnapshotID]; dup && prev.Revision >= h.Revision {
			continue
		}
		seen[h.SnapshotID] = h
	}
	afterSnaps := make([]*types.StorageSnapshotV1, 0, len(seen))
	for _, h := range seen {
		if _, ok := measuredStorageWait(h); !ok {
			notMeasured++
			continue
		}
		afterSnaps = append(afterSnaps, h)
	}
	sort.Slice(afterSnaps, func(i, j int) bool { return afterSnaps[i].CollectedAt.Before(afterSnaps[j].CollectedAt) })
	f["storage_wait_n_after_available"] = len(afterSnaps)
	f["storage_wait_after_not_measured"] = notMeasured

	switch {
	case !present:
		return unverified("plan has no before_storage_wait_samples; before storage_wait_ratio is unknown")
	case len(before) == 0:
		return unverified("before_storage_wait_samples has no valid sample")
	case len(afterSnaps) == 0:
		return unverified(fmt.Sprintf("no measured storage_wait_ratio snapshot of migrated pod %s/%s on %s in (%s, %s] (not measured: %d)",
			plan.Target.Namespace, migrated, target, movedAt.UTC().Format(time.RFC3339), windowEnd.UTC().Format(time.RFC3339), notMeasured))
	}
	// 같은 길이 비교: before 는 마지막 n 개, after 는 앞쪽 n 개(n = 둘 중 적은 개수).
	n := len(afterSnaps)
	if len(before) < n {
		n = len(before)
	}
	usedBefore := before[len(before)-n:]
	usedAfter := afterSnaps[:n]
	var bSum, aSum float64
	for _, v := range usedBefore {
		bSum += v
	}
	afterValues := make([]float64, 0, n)
	ids := make([]string, 0, n)
	for _, h := range usedAfter {
		v, _ := measuredStorageWait(h)
		aSum += v
		afterValues = append(afterValues, v)
		ids = append(ids, h.SnapshotID)
	}
	bMean, aMean := bSum/float64(n), aSum/float64(n)
	first, last := usedAfter[0], usedAfter[n-1]
	f["storage_wait_before_mean"], f["storage_wait_after_mean"] = bMean, aMean
	f["storage_wait_n_before"], f["storage_wait_n_after"] = n, n
	f["storage_wait_before_used"], f["storage_wait_after_used"] = append([]float64(nil), usedBefore...), afterValues
	f["storage_wait_after_snapshot_ids"] = ids
	f["storage_wait_after_window"] = map[string]interface{}{
		"start": first.CollectedAt.Add(-time.Duration(first.WindowSeconds * float64(time.Second))).UTC().Format(time.RFC3339Nano),
		"end":   last.CollectedAt.UTC().Format(time.RFC3339Nano),
	}
	if bMean == 0 {
		return unverified("before storage_wait_ratio mean is 0; relative change is undefined")
	}
	f["storage_wait_change_pct"] = (aMean - bMean) / bMean * 100
	out.Verdict = storageVerdictNotImproved
	out.Reason = fmt.Sprintf("after mean %.4f > before mean %.4f × (1 − %.2f)", aMean, bMean, minImp)
	if aMean <= bMean*(1-minImp) {
		out.Verdict = storageVerdictImproved
		out.Reason = fmt.Sprintf("after mean %.4f <= before mean %.4f × (1 − %.2f)", aMean, bMean, minImp)
	}
	f["storage_wait_verdict"], f["storage_wait_verdict_reason"] = out.Verdict, out.Reason
	return out
}

// applyStorageWaitEffect 는 판정해 결과에 싣고 검증 필드를 판정에 맞춘다(improved/not_improved → verified,
// 판정 불가 → unverified + 사유). 기존 효과(Effect·롤백 판단)는 그대로 두고, 기존 검증 값은 effect_verification 로 남긴다.
func (s MigrationClosedLoop) applyStorageWaitEffect(ctx context.Context, plan *types.ActionPlanV1, movedAt time.Time, result *types.ActionResultV1) {
	eff := s.judgeStorageWaitEffect(ctx, plan, movedAt)
	if result.Result == nil {
		result.Result = map[string]interface{}{}
	}
	for k, v := range eff.Fields {
		result.Result[k] = v
	}
	result.Result["effect_verification"], result.Result["effect_verification_reason"] = result.Verification, result.VerificationReason
	if eff.Verdict == types.VerificationUnverified {
		result.Verification, result.VerificationReason = types.VerificationUnverified, eff.Reason
	} else {
		result.Verification, result.VerificationReason = types.VerificationVerified, ""
	}
	num := func(key, format string) string {
		if v, ok := eff.Fields[key].(float64); ok {
			return fmt.Sprintf(format, v)
		}
		return "-"
	}
	nb, _ := eff.Fields["storage_wait_n_before"].(int)
	na, _ := eff.Fields["storage_wait_n_after"].(int)
	logP(plan.TraceID, "P6", "storage-effect trace=%s before=%s after=%s change=%s%% n=%d/%d verdict=%s source_node=%s target_node=%s reason=%q",
		plan.TraceID, num("storage_wait_before_mean", "%.4f"), num("storage_wait_after_mean", "%.4f"), num("storage_wait_change_pct", "%+.1f"),
		nb, na, eff.Verdict, sourceNode(plan), plan.Target.NodeName, eff.Reason)
}
