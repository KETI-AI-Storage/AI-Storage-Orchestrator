package ioobserve

// max_iops / max_throughput_bytes_per_sec 를 **KETI 설정값**으로 채운다.
//
// 이 두 값은 티어(장치)의 성능 상한이라 워크로드 관측으로는 나오지 않는다. 지금까지는 항상
// unavailable(사유: 교정 미측정)이었다. 글루시스 Redis 의 keti.tier.<tier>.max_* 를 읽는 경로는
// 만들지 않는다 — KETI 가 fio 로 측정해 설정(ConfigMap/env)으로 넣은 값만 쓴다.
//
//	KETI_TIER_MAX_IOPS_<TIER>        예: KETI_TIER_MAX_IOPS_NVME=250000
//	KETI_TIER_MAX_THROUGHPUT_<TIER>  예: KETI_TIER_MAX_THROUGHPUT_HDD=1200000000 (bytes/sec)
//	KETI_TIER_NAME                   글루시스 메타가 없을 때 이 파드 볼륨의 티어
//	KETI_TIER_MAX_TIERS              값을 찾아볼 티어 이름 목록(기본 "NVME,HDD")
//
// 설정이 없으면 **아무것도 바꾸지 않는다**(값을 지어내지 않는다).

import (
	"fmt"
	"strconv"
	"strings"

	"ai-storage-orchestrator/pkg/types"
)

// TierMaxValues는 한 티어의 설정된 성능 상한이다. nil 포인터는 "설정 없음"이다.
type TierMaxValues struct {
	IOPS          *float64
	ThroughputBPS *float64
}

// TierMaxConfig는 티어별 상한 설정이다. Tier 키는 대문자로 정규화한다.
type TierMaxConfig struct {
	Values map[string]TierMaxValues
	// SelfTier는 글루시스 메타가 없을 때 쓸 이 파드 볼륨의 티어다(KETI_TIER_NAME).
	SelfTier string
}

// Empty는 설정이 하나도 없는지다(없으면 출력이 지금과 같다).
func (c TierMaxConfig) Empty() bool { return len(c.Values) == 0 }

func parseFloatEnv(get func(string) string, key string) *float64 {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return nil
	}
	return &f
}

// TierMaxFromEnv는 env 에서 티어별 상한을 읽는다.
func TierMaxFromEnv(get func(string) string) TierMaxConfig {
	cfg := TierMaxConfig{Values: map[string]TierMaxValues{}, SelfTier: strings.TrimSpace(get("KETI_TIER_NAME"))}
	seen := map[string]bool{}
	var candidates []string
	add := func(list string) {
		for _, t := range strings.Split(list, ",") {
			t = strings.ToUpper(strings.TrimSpace(t))
			if t != "" && !seen[t] {
				seen[t] = true
				candidates = append(candidates, t)
			}
		}
	}
	add(get("KETI_TIER_MAX_TIERS"))
	add("NVME,HDD")
	add(get("GLUESYS_TIERS"))
	add(cfg.SelfTier)
	for _, tier := range candidates {
		v := TierMaxValues{
			IOPS:          parseFloatEnv(get, "KETI_TIER_MAX_IOPS_"+tier),
			ThroughputBPS: parseFloatEnv(get, "KETI_TIER_MAX_THROUGHPUT_"+tier),
		}
		if v.IOPS == nil && v.ThroughputBPS == nil {
			continue
		}
		cfg.Values[tier] = v
	}
	return cfg
}

// tierMaxSource는 설정값임을 밝히는 출처다(실측 교정값이 아니라 설정이라는 점을 남긴다).
const tierMaxSource = "keti tier calibration (설정 KETI_TIER_MAX_*)"

// applyTierMax는 설정된 티어 상한을 스냅샷에 넣는다. 설정이 없으면 무연산이다.
func applyTierMax(snap *types.StorageSnapshotV1, cfg TierMaxConfig, gluesysTier string) {
	if snap == nil || cfg.Empty() {
		return
	}
	tier := strings.ToUpper(strings.TrimSpace(gluesysTier))
	tierSource := "글루시스 작업 메타 storage_tier"
	if tier == "" {
		tier = strings.ToUpper(strings.TrimSpace(cfg.SelfTier))
		tierSource = "설정 KETI_TIER_NAME"
	}
	if tier == "" {
		note := "티어를 알 수 없어(글루시스 메타·KETI_TIER_NAME 없음) KETI_TIER_MAX_* 설정을 적용하지 않음"
		appendReason(&snap.Metrics.MaxIOPS, note)
		appendReason(&snap.Metrics.MaxThroughputBytesPerSec, note)
		return
	}
	v, ok := cfg.Values[tier]
	if !ok {
		note := fmt.Sprintf("티어 %s 의 KETI_TIER_MAX_* 설정이 없음", tier)
		appendReason(&snap.Metrics.MaxIOPS, note)
		appendReason(&snap.Metrics.MaxThroughputBytesPerSec, note)
		return
	}
	reason := fmt.Sprintf("티어 %s(%s)의 KETI 측정·설정값(워크로드 실측이 아님)", tier, tierSource)
	if v.IOPS != nil {
		s := measured(*v.IOPS, tierMaxSource+" max_iops", "node")
		s.Reason = reason
		snap.Metrics.MaxIOPS = s
		putNodeMetric(snap, "max_iops", *s)
	}
	if v.ThroughputBPS != nil {
		s := measured(*v.ThroughputBPS, tierMaxSource+" max_throughput_bytes_per_sec", "node")
		s.Reason = reason
		snap.Metrics.MaxThroughputBytesPerSec = s
		putNodeMetric(snap, "max_throughput_bytes_per_sec", *s)
	}
}

// appendReason은 값이 없는 칸의 사유에 설명을 덧붙인다(값·가용성은 바꾸지 않는다).
func appendReason(s **types.MetricSample, note string) {
	if s == nil || *s == nil || note == "" {
		return
	}
	cur := **s
	if cur.Availability != "unavailable" {
		return
	}
	if cur.Reason == "" {
		cur.Reason = note
	} else {
		cur.Reason = cur.Reason + "; " + note
	}
	*s = &cur
}

// putNodeMetric은 node_metrics.metrics 에 값을 넣는다(없으면 만든다).
func putNodeMetric(snap *types.StorageSnapshotV1, key string, sample types.MetricSample) {
	if snap.NodeMetrics == nil {
		snap.NodeMetrics = &types.NodeMetrics{Node: snap.Node}
	}
	if snap.NodeMetrics.Metrics == nil {
		snap.NodeMetrics.Metrics = map[string]types.MetricSample{}
	}
	snap.NodeMetrics.Metrics[key] = sample
}
