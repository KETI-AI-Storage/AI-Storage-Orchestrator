// 4대 비효율 원인(지역성 손실/티어 미스매치/단계 간 재전송/대기열·경합) 판정.
// 원인 하나만 고르지 않고 원인별로 성립/미성립/판정불가와 근거값을 낸다.
// 판정에는 available(실측) 값만 결정 근거로 쓰고, partial(proxy)·unavailable 값은 근거로 보여주되 결정에 쓰지 않는다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package metrics

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
	"sigs.k8s.io/yaml"
)

// InefficiencyRules는 configs/inefficiency-rules-v1.yaml이다.
type InefficiencyRules struct {
	Version  string `json:"version"`
	Locality struct {
		RWAmplificationMin float64 `json:"rw_amplification_min"`
		RemoteReadRatioMin float64 `json:"remote_read_ratio_min"`
	} `json:"locality"`
	Tier struct {
		RandomReadRatioMin       float64 `json:"random_read_ratio_min"`
		SmallFileRatioMin        float64 `json:"small_file_ratio_min"`
		FsyncLatencyMSMin        float64 `json:"fsync_latency_ms_min"`
		AvgIOLatencyMSMin        float64 `json:"avg_io_latency_ms_min"`
		ThroughputUtilizationMin float64 `json:"throughput_utilization_min"`
		CacheHitRatioMax         float64 `json:"cache_hit_ratio_max"`
	} `json:"tier"`
	Stage struct {
		StageTransferBytesMin float64 `json:"stage_transfer_bytes_min"`
		TempSpaceRatioMin     float64 `json:"temp_space_ratio_min"`
		MetadataOpsMin        float64 `json:"metadata_ops_min"`
	} `json:"stage"`
	Contention struct {
		StorageWaitRatioMin   float64 `json:"storage_wait_ratio_min"`
		NodeUtilRatioMin      float64 `json:"node_util_ratio_min"`
		NodeQueueDepthMin     float64 `json:"node_queue_depth_min"`
		ConcurrentJobCountMin float64 `json:"concurrent_job_count_min"`
		FsyncLatencyMSMin     float64 `json:"fsync_latency_ms_min"`
	} `json:"contention"`
}

// LoadInefficiencyRules는 규칙 파일을 읽는다. 임계값이 비어 있으면 에러다(조용한 기본값 없음).
func LoadInefficiencyRules(path string) (InefficiencyRules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return InefficiencyRules{}, fmt.Errorf("read inefficiency rules: %w", err)
	}
	return ParseInefficiencyRules(b, path)
}

// ParseInefficiencyRules는 규칙 본문을 검사한다(설정 API 의 검증도 같은 함수를 쓴다 — 판정 기준은 한 곳에만).
// origin은 에러 문구에 쓰는 출처 표시(파일 경로·ConfigMap 이름)다.
func ParseInefficiencyRules(b []byte, origin string) (InefficiencyRules, error) {
	var r InefficiencyRules
	if err := yaml.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("parse inefficiency rules: %w", err)
	}
	for name, v := range map[string]float64{
		"locality.rw_amplification_min": r.Locality.RWAmplificationMin, "locality.remote_read_ratio_min": r.Locality.RemoteReadRatioMin,
		"tier.random_read_ratio_min": r.Tier.RandomReadRatioMin, "tier.small_file_ratio_min": r.Tier.SmallFileRatioMin,
		"tier.fsync_latency_ms_min": r.Tier.FsyncLatencyMSMin, "tier.throughput_utilization_min": r.Tier.ThroughputUtilizationMin,
		"tier.avg_io_latency_ms_min": r.Tier.AvgIOLatencyMSMin,
		"tier.cache_hit_ratio_max": r.Tier.CacheHitRatioMax, "stage.stage_transfer_bytes_min": r.Stage.StageTransferBytesMin,
		"stage.temp_space_ratio_min": r.Stage.TempSpaceRatioMin, "stage.metadata_ops_min": r.Stage.MetadataOpsMin,
		"contention.storage_wait_ratio_min": r.Contention.StorageWaitRatioMin, "contention.node_util_ratio_min": r.Contention.NodeUtilRatioMin,
		"contention.node_queue_depth_min": r.Contention.NodeQueueDepthMin, "contention.concurrent_job_count_min": r.Contention.ConcurrentJobCountMin,
		"contention.fsync_latency_ms_min": r.Contention.FsyncLatencyMSMin,
	} {
		if v <= 0 {
			return r, fmt.Errorf("inefficiency rules %s: %s must be > 0", origin, name)
		}
	}
	if r.Version == "" {
		return r, fmt.Errorf("inefficiency rules %s: version required", origin)
	}
	return r, nil
}

// InefficiencyInput은 판정 입력이다. History는 같은 trace의 이전 스냅샷(단계 위치 판단)이다.
type InefficiencyInput struct {
	Snapshot *types.StorageSnapshotV1
	History  []*types.StorageSnapshotV1
	// CandidateNode는 배치(후보) 노드다. 비면 스냅샷의 실행 노드.
	CandidateNode string
	Now           time.Time
}

func ptr(v float64) *float64 { return &v }
func bptr(b bool) *bool      { return &b }

// cmpIndicator는 수치 지표를 임계값과 비교한다. available일 때만 Met을 채운다.
func cmpIndicator(name string, s *types.MetricSample, op string, thr float64) types.Indicator {
	ind := types.Indicator{Name: name, Op: op, Threshold: ptr(thr), Availability: "unavailable"}
	if s == nil {
		ind.Reason = "수집 항목 없음"
		return ind
	}
	ind.Availability, ind.Source, ind.Reason = s.Availability, s.Source, s.Reason
	if s.Value == nil || s.Stale {
		if s.Stale {
			ind.Reason = strings.TrimSpace(ind.Reason + " stale")
		}
		return ind
	}
	ind.Value = ptr(*s.Value)
	met := false
	switch op {
	case ">=":
		met = *s.Value >= thr
	case "<=":
		met = *s.Value <= thr
	}
	ind.Met = bptr(met)
	return ind
}

func decisive(i types.Indicator) bool { return i.Availability == "available" && i.Met != nil }

// undecided는 판정에 쓰지 못한 지표의 사유다. 값이 있는 proxy(partial)는 "미측정"이 아니라 판정 제외로 적는다.
func undecided(i types.Indicator) string {
	if i.Value != nil && i.Availability != "available" {
		return i.Name + ": proxy라 판정 제외(" + i.Reason + ")"
	}
	return i.Name + ": 미측정(" + i.Reason + ")"
}
func isMet(i types.Indicator) bool    { return decisive(i) && *i.Met }

func msp(s types.MetricSample) *types.MetricSample { return &s }

func nodeSample(snap *types.StorageSnapshotV1, key string) *types.MetricSample {
	if snap.NodeMetrics == nil {
		return nil
	}
	if s, ok := snap.NodeMetrics.Metrics[key]; ok {
		return &s
	}
	return nil
}

func missingOf(inds ...types.Indicator) []string {
	var out []string
	for _, i := range inds {
		if i.Availability != "available" {
			out = append(out, i.Name)
		}
	}
	return out
}

// DiagnoseInefficiency는 4대 원인을 각각 판정한다.
func DiagnoseInefficiency(in InefficiencyInput, r InefficiencyRules) *types.InefficiencyReport {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rep := &types.InefficiencyReport{APIVersion: types.InefficiencyAPIVersionV1, RulesVersion: r.Version, EvaluatedAt: now}
	s := in.Snapshot
	if s == nil {
		for _, c := range []string{types.CauseLocalityLoss, types.CauseTierMismatch, types.CauseStageRetransfer, types.CauseQueueContention} {
			rep.Causes = append(rep.Causes, types.CauseJudgment{Cause: c, Verdict: types.VerdictUndetermined, Rule: "-", Reason: "스냅샷 없음",
				Indicators: []types.Indicator{{Name: "snapshot", Availability: "unavailable", Reason: "스냅샷 없음"}}})
		}
		return rep
	}
	rep.TraceID, rep.SnapshotID, rep.Pod, rep.Node = s.TraceID, s.SnapshotID, s.Pod, s.Node
	cand := in.CandidateNode
	if cand == "" {
		cand = s.Node
	}
	rep.Causes = []types.CauseJudgment{
		locality(s, cand, r), tierMismatch(s, r), stageRetransfer(s, in.History, cand, r), contention(s, r),
	}
	return rep
}

// ① 지역성 손실: R/W 증폭률 / 원격 읽기 비율 / 후보와 볼륨의 노드·랙 일치.
func locality(s *types.StorageSnapshotV1, cand string, r InefficiencyRules) types.CauseJudgment {
	j := types.CauseJudgment{Cause: types.CauseLocalityLoss,
		Rule: fmt.Sprintf("node_rack_match==false AND (remote_read_ratio>=%.2g OR rw_amplification>=%.2g)", r.Locality.RemoteReadRatioMin, r.Locality.RWAmplificationMin)}
	amp := cmpIndicator("rw_amplification", msp(s.Metrics.RWAmplification), ">=", r.Locality.RWAmplificationMin)
	match := types.Indicator{Name: "node_rack_match", Op: "==", Availability: "unavailable"}
	remote := types.Indicator{Name: "remote_read_ratio", Op: ">=", Threshold: ptr(r.Locality.RemoteReadRatioMin), Availability: "unavailable"}
	var sn *types.TextSample
	if s.Connection != nil {
		sn = s.Connection.StorageNodeID
	}
	if sn == nil || sn.Availability != "available" || sn.Value == "" {
		reason := "storage_node_id 미수집"
		if sn != nil && sn.Reason != "" {
			reason = sn.Reason
		}
		match.Reason, remote.Reason = reason, reason
	} else {
		same := sn.Value == cand
		// 후보 노드의 랙 정보 입력이 없어 노드 일치만 비교한다(같은 랙의 다른 노드도 불일치로 본다).
		match.Text, match.Availability, match.Source = sn.Value+" vs "+cand, "available", "connection.storage_node_id(노드 비교, 후보 랙 정보 미입력으로 랙 비교 안 함)"
		match.Met = bptr(same)
		// 원격 읽기 비율: 볼륨 저장 노드가 후보와 다르면 그 볼륨의 앱 읽기는 원격이다.
		total, rem, ok := 0.0, 0.0, false
		for _, v := range s.Volumes {
			if rb, has := v.Metrics["app_read_bytes"]; has && rb.Availability == "available" && rb.Value != nil {
				ok = true
				total += *rb.Value
				if !same {
					rem += *rb.Value
				}
			}
		}
		if ok && total > 0 {
			remote.Value, remote.Availability, remote.Source = ptr(rem/total), "available", "volumes[].app_read_bytes × storage_node_id"
			remote.Met = bptr(rem/total >= r.Locality.RemoteReadRatioMin)
		} else {
			remote.Reason = "볼륨별 앱 읽기 바이트 없음(또는 0)"
		}
	}
	j.Indicators = []types.Indicator{amp, remote, match}
	switch {
	case !decisive(match):
		j.Verdict = types.VerdictUndetermined
		j.MissingInputs = []string{"storage_node_id", "rack_id"}
		j.Reason = "볼륨 위치(노드·랙)를 알 수 없어 판정 보류: " + match.Reason
	case *match.Met:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "후보 노드와 볼륨 저장 노드가 같음"
	case isMet(remote) || isMet(amp):
		j.Verdict, j.Reason = types.VerdictEstablished, "볼륨이 원격 노드에 있고 원격 읽기 비율 또는 R/W 증폭률이 임계 이상"
	case decisive(remote) || decisive(amp):
		j.Verdict, j.Reason = types.VerdictNotEstablished, "원격 배치지만 원격 읽기·증폭률이 임계 미만"
	default:
		j.Verdict, j.MissingInputs, j.Reason = types.VerdictUndetermined, missingOf(remote, amp), "원격 읽기·증폭률로 판정 불가: "+undecided(remote)+"; "+undecided(amp)
	}
	return j
}

// dominantVolume은 앱 바이트가 가장 큰 볼륨의 연결 정보(현재 티어)다.
func dominantVolume(s *types.StorageSnapshotV1) (types.VolumeRef, bool) {
	if s.Connection == nil || len(s.Connection.Volumes) == 0 {
		return types.VolumeRef{}, false
	}
	best, bestBytes := s.Connection.Volumes[0], -1.0
	for _, ref := range s.Connection.Volumes {
		for _, v := range s.Volumes {
			if v.PVC != ref.PVC {
				continue
			}
			b := 0.0
			for _, k := range []string{"app_read_bytes", "app_write_bytes"} {
				if m, ok := v.Metrics[k]; ok && m.Value != nil {
					b += *m.Value
				}
			}
			if b > bestBytes {
				best, bestBytes = ref, b
			}
		}
	}
	return best, true
}

// ② 티어 미스매치: I/O 유형 / 현재 티어 적합도 / 소형·랜덤 비율 / 캐시 적중률 (+ 티어 성능 압박).
func tierMismatch(s *types.StorageSnapshotV1, r InefficiencyRules) types.CauseJudgment {
	j := types.CauseJudgment{Cause: types.CauseTierMismatch,
		Rule: fmt.Sprintf("tier_fit==0(요구 Tier1인데 Tier2) AND throughput_utilization>=%.2g", r.Tier.ThroughputUtilizationMin)}
	rnd := cmpIndicator("random_read_ratio", s.Metrics.RandomReadRatio, ">=", r.Tier.RandomReadRatioMin)
	small := cmpIndicator("small_file_ratio", msp(s.Metrics.SmallFileRatio), ">=", r.Tier.SmallFileRatioMin)
	fs := cmpIndicator("fsync_avg_latency_ms", s.Metrics.FsyncAvgLatencyMS, ">=", r.Tier.FsyncLatencyMSMin)
	cache := cmpIndicator("cache_hit_ratio", msp(s.Metrics.CacheHitRatio), "<=", r.Tier.CacheHitRatioMax)
	// I/O 유형 분류
	io := types.Indicator{Name: "io_type", Availability: "unavailable"}
	switch {
	case isMet(fs):
		io.Text = "write_sync"
	case isMet(rnd) || isMet(small):
		io.Text = "random_small"
	case decisive(rnd) && decisive(small):
		io.Text = "sequential_large"
	}
	if io.Text != "" {
		io.Availability, io.Source = "available", "random_read_ratio·small_file_ratio·fsync_avg_latency_ms 분류"
	} else {
		io.Reason = "랜덤·소형파일·fsync 지표 부족"
	}
	cur := types.Indicator{Name: "current_tier", Availability: "unavailable"}
	if v, ok := dominantVolume(s); ok && v.StorageTier != "" {
		cur.Text, cur.Source = v.StorageTier, "connection.volumes[].storage_tier ("+v.TierSource+")"
		if v.StorageTier == "Tier1" || v.StorageTier == "Tier2" {
			cur.Availability = "available"
		} else {
			cur.Reason = "현재 티어가 " + v.StorageTier + "(실증 2티어로 판정 불가): " + v.TierReason
		}
		if v.TierSource == "synthetic" {
			cur.Reason = strings.TrimSpace(cur.Reason + " tier_source=synthetic(모의 풀)")
		}
	} else {
		cur.Reason = "볼륨 티어 판정 결과 없음"
	}
	fit := types.Indicator{Name: "tier_fit", Availability: "unavailable", Source: "io_type × current_tier"}
	if io.Availability == "available" && cur.Availability == "available" {
		want := "Tier2"
		if io.Text != "sequential_large" {
			want = "Tier1"
		}
		f := 1.0
		if want == "Tier1" && cur.Text == "Tier2" {
			f = 0 // 성능 부족(미스매치)
		} else if want == "Tier2" && cur.Text == "Tier1" {
			f = 0.5 // 과잉 배치(성능 문제 아님)
		}
		fit.Value, fit.Availability, fit.Text = ptr(f), "available", "required="+want
	} else {
		fit.Reason = "I/O 유형 또는 현재 티어 미확정"
	}
	// 티어 성능 압박: 볼륨(파드) 처리량 / 티어 최대 처리량
	util := types.Indicator{Name: "throughput_utilization", Op: ">=", Threshold: ptr(r.Tier.ThroughputUtilizationMin), Availability: "unavailable"}
	maxT := s.Metrics.MaxThroughputBytesPerSec
	switch {
	case maxT == nil || maxT.Availability != "available" || maxT.Value == nil || *maxT.Value <= 0:
		util.Reason = "티어 최대 처리량 기준값 없음"
		if maxT != nil && maxT.Reason != "" {
			util.Reason += ": " + maxT.Reason
		}
	case s.Metrics.ReadThroughputBPS.Availability != "available" || s.Metrics.WriteThroughputBPS.Availability != "available":
		util.Reason = "볼륨 처리량 미측정"
	default:
		v := (*s.Metrics.ReadThroughputBPS.Value + *s.Metrics.WriteThroughputBPS.Value) / *maxT.Value
		util.Value, util.Availability, util.Source, util.Met = ptr(v), "available", "(read+write throughput)/max_throughput_bytes_per_sec", bptr(v >= r.Tier.ThroughputUtilizationMin)
	}
	lat := cmpIndicator("node_avg_io_latency_ms", nodeSample(s, "avg_io_latency_ms"), ">=", r.Tier.AvgIOLatencyMSMin)
	if lat.Availability == "available" {
		// 노드 디바이스 지연은 티어(볼륨) 귀속이 아니므로 근거로만 보인다.
		lat.Availability, lat.Reason = "partial", "디바이스 단위 지연(티어 귀속 불가), 참고값"
	}
	j.Indicators = []types.Indicator{io, cur, fit, rnd, small, fs, cache, util, lat}
	switch {
	case fit.Availability != "available":
		j.Verdict = types.VerdictUndetermined
		j.MissingInputs = missingOf(io, cur)
		j.Reason = "티어 적합도 판정 보류: " + strings.TrimSpace(io.Reason+" "+cur.Reason)
	case *fit.Value > 0:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "현재 티어가 I/O 유형 요구 이상("+fit.Text+", current="+cur.Text+")"
	case decisive(util) && *util.Met:
		j.Verdict, j.Reason = types.VerdictEstablished, "I/O 유형("+io.Text+")이 Tier1을 요구하나 Tier2에 있고 티어 처리량이 포화"
	case decisive(util):
		j.Verdict, j.Reason = types.VerdictNotEstablished, "티어 불일치이나 처리량 여유 있음"
	default:
		j.Verdict = types.VerdictUndetermined
		j.MissingInputs = []string{"max_throughput_bytes_per_sec", "max_iops"}
		j.Reason = "티어 적합도 0(" + io.Text + " on " + cur.Text + ")이나 성능 압박 판정 보류: " + util.Reason
	}
	return j
}

// PrevStageLocation은 이번 단계가 읽는 PVC를 쓴 가장 최근 이전 단계의 노드다.
func PrevStageLocation(s *types.StorageSnapshotV1, hist []*types.StorageSnapshotV1) (string, string, bool) {
	stage := ""
	if s.Connection != nil {
		stage = s.Connection.StageID
	}
	reads := map[string]bool{}
	for _, v := range s.Volumes {
		if m, ok := v.Metrics["app_read_bytes"]; ok && m.Value != nil && *m.Value > 0 {
			reads[v.PVC] = true
		}
	}
	sorted := append([]*types.StorageSnapshotV1(nil), hist...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].CollectedAt.After(sorted[j].CollectedAt) })
	for _, h := range sorted {
		if h == nil || h.SnapshotID == s.SnapshotID || h.Connection == nil || h.Connection.StageID == stage || !h.CollectedAt.Before(s.CollectedAt) {
			continue
		}
		for _, v := range h.Volumes {
			if m, ok := v.Metrics["app_write_bytes"]; ok && m.Value != nil && *m.Value > 0 && reads[v.PVC] {
				return h.Node, h.Connection.StageID, true
			}
		}
	}
	return "", "", false
}

// ③ 단계 간 재전송: 단계 전환 전송량 / 이전 단계 출력 위치 일치 / 임시공간 부족 / 메타데이터 부하.
func stageRetransfer(s *types.StorageSnapshotV1, hist []*types.StorageSnapshotV1, cand string, r InefficiencyRules) types.CauseJudgment {
	j := types.CauseJudgment{Cause: types.CauseStageRetransfer,
		Rule: fmt.Sprintf("stage_transfer_bytes>=%.0f AND (prev_stage_location_match==false OR metadata_ops>=%.0f OR temp_space_ratio>=%.2g)", r.Stage.StageTransferBytesMin, r.Stage.MetadataOpsMin, r.Stage.TempSpaceRatioMin)}
	tr := cmpIndicator("stage_transfer_bytes", s.Metrics.StageTransferBytes, ">=", r.Stage.StageTransferBytesMin)
	loc := types.Indicator{Name: "prev_stage_location_match", Op: "==", Availability: "unavailable"}
	if node, stage, ok := PrevStageLocation(s, hist); ok {
		loc.Text, loc.Availability, loc.Source = node, "available", "이전 단계("+stage+") 스냅샷 실행 노드 vs 후보 "+cand
		loc.Met = bptr(node == cand)
	} else {
		loc.Reason = "이번 단계 입력 PVC를 쓴 이전 단계 관측 기록 없음"
	}
	meta := cmpIndicator("metadata_ops", msp(s.Metrics.MetadataOps), ">=", r.Stage.MetadataOpsMin)
	tmp := types.Indicator{Name: "temp_space_shortage", Op: ">=", Threshold: ptr(r.Stage.TempSpaceRatioMin), Availability: "unavailable"}
	peak, avail := s.Metrics.TempSpacePeakBytes, s.Metrics.VolumeAvailableBytes
	if peak.Value != nil && peak.Availability == "available" && avail != nil && avail.Value != nil && *avail.Value > 0 {
		v := *peak.Value / *avail.Value
		tmp.Value, tmp.Met, tmp.Source = ptr(v), bptr(v >= r.Stage.TempSpaceRatioMin), "temp_space_peak_bytes/volume_available_bytes"
		tmp.Availability = avail.Availability
		if avail.Availability != "available" {
			tmp.Reason = "볼륨 가용량이 proxy: " + avail.Reason
		}
	} else {
		tmp.Reason = "임시공간 피크 또는 볼륨 가용량 미측정"
	}
	j.Indicators = []types.Indicator{tr, loc, tmp, meta}
	secondaryMet := (decisive(loc) && !*loc.Met) || isMet(meta) || isMet(tmp)
	secondaryKnown := decisive(loc) || decisive(meta) || decisive(tmp)
	switch {
	case !decisive(tr):
		j.Verdict, j.MissingInputs, j.Reason = types.VerdictUndetermined, []string{"stage_transfer_bytes"}, "단계 전환 전송량으로 판정 불가: "+undecided(tr)
	case !*tr.Met:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "단계 전환 전송량이 임계 미만"
	case secondaryMet:
		j.Verdict, j.Reason = types.VerdictEstablished, "단계 전환 전송량이 임계 이상이고 이전 단계 위치 불일치·메타데이터·임시공간 중 하나가 성립"
	case secondaryKnown:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "전송량은 크지만 이전 단계와 같은 노드이고 부하 지표 정상"
	default:
		j.Verdict, j.MissingInputs, j.Reason = types.VerdictUndetermined, missingOf(loc, meta, tmp), "전송량 이외 판단값 미측정"
	}
	return j
}

// ④ 대기열·경합: 볼륨별 대기 비율 / 노드별 I/O 편중 / 동시 Job 경합 / 쓰기 동기화 병목.
func contention(s *types.StorageSnapshotV1, r InefficiencyRules) types.CauseJudgment {
	j := types.CauseJudgment{Cause: types.CauseQueueContention,
		Rule: fmt.Sprintf("storage_wait_ratio>=%.2g AND (node_util>=%.2g OR node_queue_depth>=%.2g OR concurrent_job_count>=%.0f OR fsync_avg_latency_ms>=%.0f)",
			r.Contention.StorageWaitRatioMin, r.Contention.NodeUtilRatioMin, r.Contention.NodeQueueDepthMin, r.Contention.ConcurrentJobCountMin, r.Contention.FsyncLatencyMSMin)}
	wait := cmpIndicator("storage_wait_ratio", msp(s.Metrics.StorageWaitRatio), ">=", r.Contention.StorageWaitRatioMin)
	util := cmpIndicator("node_util_ratio", nodeSample(s, "util_ratio"), ">=", r.Contention.NodeUtilRatioMin)
	queue := cmpIndicator("node_queue_depth", nodeSample(s, "queue_depth"), ">=", r.Contention.NodeQueueDepthMin)
	conc := cmpIndicator("concurrent_job_count", s.Metrics.ConcurrentJobCount, ">=", r.Contention.ConcurrentJobCountMin)
	fs := cmpIndicator("fsync_avg_latency_ms", s.Metrics.FsyncAvgLatencyMS, ">=", r.Contention.FsyncLatencyMSMin)
	j.Indicators = []types.Indicator{wait, util, queue, conc, fs}
	others := []types.Indicator{util, queue, conc, fs}
	anyMet, anyKnown := false, false
	var metNames []string
	for _, o := range others {
		if decisive(o) {
			anyKnown = true
			if *o.Met {
				anyMet = true
				metNames = append(metNames, o.Name)
			}
		}
	}
	switch {
	case !decisive(wait):
		j.Verdict, j.MissingInputs, j.Reason = types.VerdictUndetermined, []string{"storage_wait_ratio"}, "I/O 대기 비율 미측정: "+wait.Reason
	case !*wait.Met:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "I/O 대기 비율이 임계 미만"
	case anyMet:
		j.Verdict, j.Reason = types.VerdictEstablished, "I/O 대기 비율이 임계 이상이고 경합 근거 성립: "+strings.Join(metNames, ",")
	case anyKnown:
		j.Verdict, j.Reason = types.VerdictNotEstablished, "I/O 대기는 높지만 노드 편중·동시 Job·쓰기 동기화 근거 없음"
	default:
		j.Verdict, j.MissingInputs, j.Reason = types.VerdictUndetermined, missingOf(others...), "경합 근거 지표 미측정"
	}
	return j
}

// IOTypeOf는 판정 결과의 io_type 분류값이다(없으면 빈 문자열).
func IOTypeOf(rep *types.InefficiencyReport) string {
	if rep == nil {
		return ""
	}
	for _, c := range rep.Causes {
		for _, i := range c.Indicators {
			if i.Name == "io_type" && i.Availability == "available" {
				return i.Text
			}
		}
	}
	return ""
}
