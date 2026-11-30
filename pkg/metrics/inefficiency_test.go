package metrics

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func av(v float64, scope string) *types.MetricSample {
	return &types.MetricSample{Value: &v, Availability: "available", Quality: "measured", Source: "fixture", Scope: scope}
}
func pa(v float64, reason string) *types.MetricSample {
	return &types.MetricSample{Value: &v, Availability: "partial", Quality: "proxy", Source: "fixture", Reason: reason}
}
func un(reason string) *types.MetricSample {
	return &types.MetricSample{Availability: "unavailable", Quality: "missing", Source: "none", Reason: reason}
}
func txt(v string) *types.TextSample {
	return &types.TextSample{Value: v, Availability: "available", Quality: "measured", Source: "fixture"}
}
func txtUn(reason string) *types.TextSample {
	return &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "none", Reason: reason}
}

func rules(t *testing.T) InefficiencyRules {
	t.Helper()
	r, err := LoadInefficiencyRules(filepath.Join("..", "..", "configs", "inefficiency-rules-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func baseSnapshot() *types.StorageSnapshotV1 {
	s := &types.StorageSnapshotV1{SnapshotID: "s1", TraceID: "tr", Pod: "ns/p", Node: "node-a", CollectedAt: time.Unix(2000, 0),
		Connection: &types.SnapshotConnection{StageID: "train",
			StorageNodeID: txtUn("로컬 디스크 단일 구성으로 노드·랙 구분 없음"), RackID: txtUn("로컬 디스크 단일 구성으로 노드·랙 구분 없음"),
			Volumes: []types.VolumeRef{{PVC: "pvc-a", MountPath: "/a", StorageTier: "Tier2", TierSource: "synthetic"}}},
		Volumes: []types.VolumeMetrics{{PVC: "pvc-a", MountPath: "/a", Metrics: map[string]types.MetricSample{"app_read_bytes": *av(800, "volume"), "app_write_bytes": *av(10, "volume")}}},
		NodeMetrics: &types.NodeMetrics{Node: "node-a", Metrics: map[string]types.MetricSample{
			"avg_io_latency_ms": *av(25, "node"), "util_ratio": *av(0.9, "node"), "queue_depth": *av(3, "node")}},
	}
	m := &s.Metrics
	m.RWAmplification = *av(2.5, "pod")
	m.RandomReadRatio = av(0.9, "pod")
	m.SmallFileRatio = *av(0.7, "pod")
	m.FsyncAvgLatencyMS = av(2, "pod")
	m.CacheHitRatio = *pa(0.3, "스토리지 캐시 계층 부재, 페이지 캐시 범위만 관측")
	m.ReadThroughputBPS = *av(50e6, "pod")
	m.WriteThroughputBPS = *av(10e6, "pod")
	m.MaxThroughputBytesPerSec = un("단일 물리 디스크(sda) 운영 중, 캘리브레이션 부하가 동시 측정값을 오염시킴")
	m.StageTransferBytes = av(4<<20, "workflow")
	m.MetadataOps = *av(5000, "pod")
	m.TempSpacePeakBytes = *av(1<<30, "pod")
	m.VolumeAvailableBytes = pa(250e9, "단일 NFS export의 하위 디렉터리라 statvfs가 공유 파일시스템 전체 용량을 반환")
	m.StorageWaitRatio = *av(0.35, "pod")
	m.ConcurrentJobCount = av(3, "node")
	return s
}

func judgment(t *testing.T, r *types.InefficiencyReport, cause string) types.CauseJudgment {
	t.Helper()
	for _, c := range r.Causes {
		if c.Cause == cause {
			return c
		}
	}
	t.Fatalf("cause %s missing", cause)
	return types.CauseJudgment{}
}

func TestReportHasAllFourCausesWithIndicators(t *testing.T) {
	r := DiagnoseInefficiency(InefficiencyInput{Snapshot: baseSnapshot()}, rules(t))
	if len(r.Causes) != 4 || r.RulesVersion != "inefficiency-rules-v1" {
		t.Fatalf("report = %+v", r)
	}
	for _, c := range r.Causes {
		if len(c.Indicators) == 0 || c.Reason == "" || c.Rule == "" {
			t.Fatalf("%s incomplete: %+v", c.Cause, c)
		}
	}
}

func TestLocalityLoss(t *testing.T) {
	ru := rules(t)
	// 4.80: 노드·랙 정보 없음 → 판정불가 + 누락 입력 명시
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: baseSnapshot()}, ru), types.CauseLocalityLoss)
	if c.Verdict != types.VerdictUndetermined || !contains(c.MissingInputs, "storage_node_id") || !strings.Contains(c.Reason, "노드·랙 구분 없음") {
		t.Fatalf("4.80 locality = %+v", c)
	}
	// fixture: 볼륨이 다른 노드 → 원격 읽기 100% → 성립
	s := baseSnapshot()
	s.Connection.StorageNodeID, s.Connection.RackID = txt("node-b"), txt("rack-1")
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseLocalityLoss)
	if c.Verdict != types.VerdictEstablished || indicator(c, "remote_read_ratio").Value == nil || *indicator(c, "remote_read_ratio").Value != 1 {
		t.Fatalf("remote locality = %+v", c)
	}
	// fixture: 같은 노드 → 미성립
	s.Connection.StorageNodeID = txt("node-a")
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseLocalityLoss)
	if c.Verdict != types.VerdictNotEstablished {
		t.Fatalf("local = %+v", c)
	}
}

func TestTierMismatch(t *testing.T) {
	ru := rules(t)
	// 4.80: 티어 최대 처리량 없음 → 성능 압박 판단 불가 → 판정불가
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: baseSnapshot()}, ru), types.CauseTierMismatch)
	if c.Verdict != types.VerdictUndetermined || !contains(c.MissingInputs, "max_throughput_bytes_per_sec") {
		t.Fatalf("4.80 tier = %+v", c)
	}
	if io := indicator(c, "io_type"); io.Text != "random_small" {
		t.Fatalf("io_type = %+v", io)
	}
	if fit := indicator(c, "tier_fit"); fit.Value == nil || *fit.Value != 0 {
		t.Fatalf("random on Tier2 must be unfit: %+v", fit)
	}
	// fixture: 기준값 있음 + 처리량 포화 → 성립
	s := baseSnapshot()
	s.Metrics.MaxThroughputBytesPerSec = av(70e6, "volume")
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseTierMismatch)
	if c.Verdict != types.VerdictEstablished {
		t.Fatalf("saturated tier = %+v", c)
	}
	// fixture: Tier1에 랜덤 → 적합 → 미성립
	s.Connection.Volumes[0].StorageTier = "Tier1"
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseTierMismatch)
	if c.Verdict != types.VerdictNotEstablished {
		t.Fatalf("fit tier = %+v", c)
	}
	// unmapped 티어 → 판정불가
	s.Connection.Volumes[0].StorageTier = "unmapped"
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseTierMismatch)
	if c.Verdict != types.VerdictUndetermined {
		t.Fatalf("unmapped = %+v", c)
	}
}

func TestStageRetransfer(t *testing.T) {
	ru := rules(t)
	prev := &types.StorageSnapshotV1{SnapshotID: "s0", TraceID: "tr", Node: "node-b", CollectedAt: time.Unix(1000, 0),
		Connection: &types.SnapshotConnection{StageID: "preprocess"},
		Volumes:    []types.VolumeMetrics{{PVC: "pvc-a", Metrics: map[string]types.MetricSample{"app_write_bytes": *av(4<<20, "volume")}}}}
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: baseSnapshot(), History: []*types.StorageSnapshotV1{prev}}, ru), types.CauseStageRetransfer)
	if c.Verdict != types.VerdictEstablished || indicator(c, "prev_stage_location_match").Met == nil {
		t.Fatalf("stage = %+v", c)
	}
	if loc := indicator(c, "prev_stage_location_match"); loc.Text != "node-b" {
		t.Fatalf("prev location = %+v", loc)
	}
	// 임시공간 판단은 proxy(공유 FS 가용)라 결정에 쓰지 않는다
	if tmp := indicator(c, "temp_space_shortage"); tmp.Availability != "partial" {
		t.Fatalf("temp = %+v", tmp)
	}
	// 전송량이 임계 미만이면 미성립
	s := baseSnapshot()
	s.Metrics.StageTransferBytes = av(100, "workflow")
	if c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseStageRetransfer); c.Verdict != types.VerdictNotEstablished {
		t.Fatalf("small transfer = %+v", c)
	}
	// 전송량 미가용 → 판정불가
	s.Metrics.StageTransferBytes = un("같은 workflow의 이전 단계 쓰기 관측 기록 없음")
	if c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseStageRetransfer); c.Verdict != types.VerdictUndetermined {
		t.Fatalf("no transfer data = %+v", c)
	}
}

func TestQueueContention(t *testing.T) {
	ru := rules(t)
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: baseSnapshot()}, ru), types.CauseQueueContention)
	if c.Verdict != types.VerdictEstablished {
		t.Fatalf("contention = %+v", c)
	}
	s := baseSnapshot()
	s.Metrics.StorageWaitRatio = *av(0.01, "pod")
	if c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseQueueContention); c.Verdict != types.VerdictNotEstablished {
		t.Fatalf("low wait = %+v", c)
	}
	s = baseSnapshot()
	s.Metrics.StorageWaitRatio = *un("노드 에이전트 미응답")
	if c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseQueueContention); c.Verdict != types.VerdictUndetermined || !contains(c.MissingInputs, "storage_wait_ratio") {
		t.Fatalf("no wait = %+v", c)
	}
	// 대기는 높지만 노드·동시성·fsync 모두 정상 → 미성립
	s = baseSnapshot()
	s.NodeMetrics.Metrics["util_ratio"] = *av(0.1, "node")
	s.NodeMetrics.Metrics["queue_depth"] = *av(0.2, "node")
	s.Metrics.ConcurrentJobCount = av(0, "node")
	if c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseQueueContention); c.Verdict != types.VerdictNotEstablished {
		t.Fatalf("isolated wait = %+v", c)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func indicator(c types.CauseJudgment, name string) types.Indicator {
	for _, i := range c.Indicators {
		if i.Name == name {
			return i
		}
	}
	return types.Indicator{}
}

// 규칙 파일의 모든 임계값은 필수다 — 빠지면 0이 되어 조용히 항상 성립하는 판정이 된다(리뷰 #21).
func TestLoadInefficiencyRulesRequiresAvgLatency(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "configs", "inefficiency-rules-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(src), "\n") {
		if !strings.Contains(l, "avg_io_latency_ms_min") {
			kept = append(kept, l)
		}
	}
	p := filepath.Join(t.TempDir(), "r.yaml")
	_ = os.WriteFile(p, []byte(strings.Join(kept, "\n")), 0o644)
	if _, err := LoadInefficiencyRules(p); err == nil || !strings.Contains(err.Error(), "avg_io_latency_ms_min") {
		t.Fatalf("missing avg_io_latency_ms_min must be rejected: %v", err)
	}
}

// node_rack_match는 현재 노드만 비교한다(후보 노드의 랙 정보 입력 없음) — 그 사실을 근거에 명시한다.
func TestLocalityRackComparisonStated(t *testing.T) {
	s := baseSnapshot()
	s.Connection.StorageNodeID, s.Connection.RackID = txt("node-b"), txt("rack-1")
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, rules(t)), types.CauseLocalityLoss)
	if m := indicator(c, "node_rack_match"); !strings.Contains(m.Source, "랙") {
		t.Fatalf("rack comparison basis must be stated: %+v", m)
	}
}

// TestProxyIndicatorsLabelledNotMissing는 proxy(partial) 값은 판정에 쓰지 않되 "미측정"이 아니라 "proxy라 판정 제외"로 적는지 검증한다.
func TestProxyIndicatorsLabelledNotMissing(t *testing.T) {
	ru := rules(t)
	s := baseSnapshot()
	s.Metrics.StageTransferBytes = pa(4<<20, "산출물·재전송 경로 식별 불가")
	c := judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseStageRetransfer)
	if c.Verdict != types.VerdictUndetermined || !strings.Contains(c.Reason, "proxy") || strings.Contains(c.Reason, "미측정") {
		t.Fatalf("stage proxy = %+v", c)
	}
	s = baseSnapshot()
	s.Connection.StorageNodeID, s.Connection.RackID = txt("node-b"), txt("rack-1")
	s.Metrics.RWAmplification = *pa(2.5, "규격 OST device 바이트 아님")
	s.Volumes = nil
	c = judgment(t, DiagnoseInefficiency(InefficiencyInput{Snapshot: s}, ru), types.CauseLocalityLoss)
	if c.Verdict != types.VerdictUndetermined || !strings.Contains(c.Reason, "rw_amplification: proxy") {
		t.Fatalf("locality proxy = %+v", c)
	}
}
