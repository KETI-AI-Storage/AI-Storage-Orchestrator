package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
)

type listRepo struct {
	items []*types.StorageSnapshotV1
	calls int
	// addAfter: 이 횟수만큼 조회된 뒤 마이그레이션 후 스냅샷이 도착한다.
	addAfter int
	late     *types.StorageSnapshotV1
}

func (r *listRepo) Put(_ context.Context, s *types.StorageSnapshotV1) error {
	r.items = append(r.items, s)
	return nil
}
func (r *listRepo) Get(_ context.Context, ref string) (*types.StorageSnapshotV1, error) {
	for _, s := range r.items {
		if s.SnapshotID == snapshotIDFromRef(ref) {
			return s, nil
		}
	}
	return nil, nil
}
func (r *listRepo) GetLatestByTrace(_ context.Context, trace string) (*types.StorageSnapshotV1, error) {
	var latest *types.StorageSnapshotV1
	for _, s := range r.items {
		if s.TraceID == trace && (latest == nil || s.CollectedAt.After(latest.CollectedAt)) {
			latest = s
		}
	}
	return latest, nil
}
func (r *listRepo) ListByTrace(_ context.Context, trace string) ([]*types.StorageSnapshotV1, error) {
	r.calls++
	if r.late != nil && r.calls > r.addAfter {
		r.items = append(r.items, r.late)
		r.late = nil
	}
	var out []*types.StorageSnapshotV1
	for _, s := range r.items {
		if s.TraceID == trace {
			out = append(out, s)
		}
	}
	return out, nil
}

func snapAt(id, node string, at int64, tput float64) *types.StorageSnapshotV1 {
	s := measuredSnapshot(id, node, tput)
	s.CollectedAt = time.Unix(at, 0)
	return s
}

// after 스냅샷은 마이그레이션 대상 노드에서 before 이후에 수집된 것만 쓴다.
// 원본 파드의 종료 시 마지막 구간(소스 노드, before보다 늦음)은 after가 아니다.
func TestAfterSnapshotPrefersMigratedPodOnTargetNode(t *testing.T) {
	before := snapAt("before", "source", 100, 100)
	finalFlush := snapAt("source-final", "source", 150, 90)
	after := snapAt("after", "target", 200, 140)
	repo := &listRepo{items: []*types.StorageSnapshotV1{before, finalFlush, after}}
	s := MigrationClosedLoop{Snapshots: repo, PollingInterval: time.Millisecond}
	plan := &types.ActionPlanV1{TraceID: "trace-1", Target: types.ActionTarget{NodeName: "target"}}
	got, err := s.afterSnapshot(context.Background(), plan, before)
	if err != nil || got == nil || got.SnapshotID != "after" {
		t.Fatalf("after = %+v %v", got, err)
	}
}

// 마이그레이션 직후에는 새 파드의 첫 구간이 아직 없을 수 있으므로 AfterSnapshotWait 동안 기다린다.
func TestAfterSnapshotWaitsForFirstWindow(t *testing.T) {
	before := snapAt("before", "source", 100, 100)
	repo := &listRepo{items: []*types.StorageSnapshotV1{before}, addAfter: 3, late: snapAt("after", "target", 200, 50)}
	s := MigrationClosedLoop{Snapshots: repo, PollingInterval: time.Millisecond, AfterSnapshotWait: time.Second}
	plan := &types.ActionPlanV1{TraceID: "trace-1", Target: types.ActionTarget{NodeName: "target"}}
	got, err := s.afterSnapshot(context.Background(), plan, before)
	if err != nil || got == nil || got.SnapshotID != "after" {
		t.Fatalf("after = %+v %v (calls=%d)", got, err, repo.calls)
	}
}

func TestClassifyEffectRecordsThroughputValues(t *testing.T) {
	rules := EffectRules{Version: "v", ImprovedThroughputRatioMin: 0.1, DegradedThroughputRatioMax: -0.1}
	e := classifyEffect(measuredSnapshot("b", "s", 100), measuredSnapshot("a", "t", 150), rules)
	if e.Classification != "IMPROVED" || e.BeforeThroughputBPS == nil || e.AfterThroughputBPS == nil || *e.AfterThroughputBPS <= *e.BeforeThroughputBPS || e.Source == "" {
		t.Fatalf("effect = %+v", e)
	}
	u := classifyEffect(measuredSnapshot("b", "s", 100), measuredSnapshotWithoutThroughput("a"), rules)
	if u.Classification != "UNKNOWN" || u.Reason == "" {
		t.Fatalf("unknown effect must carry reason: %+v", u)
	}
}

// 대기 후에도 이동된 파드의 스냅샷이 없으면, 원본 파드 식별자로 대상 노드를 재수집(capture)하지 않는다 —
// 이동된 워크로드의 값이 아니므로 효과 판정에 쓰면 안 된다(리뷰 #17). 오류로 돌려 UNKNOWN+사유가 되게 한다.
func TestAfterSnapshotNoFallbackCaptureWithOriginalIdentity(t *testing.T) {
	before := snapAt("before", "source", 100, 100)
	repo := &listRepo{items: []*types.StorageSnapshotV1{before}}
	s := MigrationClosedLoop{Snapshots: repo, PollingInterval: time.Millisecond, AfterSnapshotWait: 5 * time.Millisecond,
		Collector: metrics.StorageCollector{Reader: closedLoopMetricReader{}}} // 운영처럼 capture가 값을 돌려줄 수 있는 상태
	plan := &types.ActionPlanV1{TraceID: "trace-1", ContextID: "ctx-1", Target: types.ActionTarget{Kind: "Pod", Namespace: "ns", Name: "orig-pod", NodeName: "target"}, Parameters: map[string]interface{}{"pvc": "data"}}
	got, err := s.afterSnapshot(context.Background(), plan, before)
	if err == nil || got != nil {
		t.Fatalf("must not fabricate an after snapshot from the original pod identity: %+v %v", got, err)
	}
}
