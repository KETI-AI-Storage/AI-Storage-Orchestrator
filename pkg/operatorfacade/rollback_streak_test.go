package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func moveRes(id, to string, at time.Time, rollback bool, effect string) *types.ActionResultV1 {
	st := types.ActionResultSucceeded
	if rollback {
		st = types.ActionResultRolledBack
	}
	return &types.ActionResultV1{ActionID: id, Status: st, RollbackRequired: rollback, MovedTo: to, CompletedAt: at,
		Effect: types.ActionEffect{Classification: effect}}
}

// v2.13 보고서 진동 방지 "연속 2회 롤백 시 다음 순위 후보로 전환": 워크로드(trace)가 같은 후보에서 연속 2회 롤백되면 그 후보를 뺀다.
// 그 사이 성공 판정(IMPROVED)이 나오면 0 부터 다시 센다.
func TestExcludedAfterTwoConsecutiveRollbacks(t *testing.T) {
	t0 := time.Unix(1000, 0)
	ex := excludedAfterRollbacks([]*types.ActionResultV1{
		moveRes("a", "n2", t0, true, "DEGRADED"),
		moveRes("b", "n2", t0.Add(time.Hour), true, "DEGRADED"),
		moveRes("c", "n3", t0.Add(2*time.Hour), true, "DEGRADED"),
	})
	if _, ok := ex["n2"]; !ok || len(ex) != 1 {
		t.Fatalf("n2 (2 consecutive rollbacks) excluded, n3 (1) not: %v", ex)
	}
	ex = excludedAfterRollbacks([]*types.ActionResultV1{
		moveRes("a", "n2", t0, true, "DEGRADED"),
		moveRes("s", "n4", t0.Add(30*time.Minute), false, "IMPROVED"), // 성공 → 초기화
		moveRes("b", "n2", t0.Add(time.Hour), true, "DEGRADED"),
	})
	if len(ex) != 0 {
		t.Fatalf("a success in between resets the streak: %v", ex)
	}
	// 순서는 완료 시각 기준(목록 순서와 무관)
	ex = excludedAfterRollbacks([]*types.ActionResultV1{
		moveRes("b", "n2", t0.Add(time.Hour), true, "DEGRADED"),
		moveRes("s", "n4", t0.Add(90*time.Minute), false, "IMPROVED"),
		moveRes("a", "n2", t0, true, "DEGRADED"),
	})
	if len(ex) != 0 {
		t.Fatalf("success after both rollbacks resets: %v", ex)
	}
}

func TestGuardRejectsExcludedCandidate(t *testing.T) {
	store := NewMemoryActionResultStore()
	plan := cpuPlan()
	plan.Target.NodeName = "node-target"
	t0 := time.Now().Add(-3 * time.Hour)
	for i, id := range []string{"m1", "m2"} {
		r := moveRes(id, "node-target", t0.Add(time.Duration(i)*time.Hour), true, "DEGRADED")
		r.TraceID, r.Target, r.IdempotencyKey, r.WorkloadKey = plan.TraceID, plan.Target, id, workloadKey(plan)
		r.FrozenUntil = time.Time{} // 동결 규칙과 따로 본다
		if err := store.Put(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	s := MigrationClosedLoop{Results: store, Now: time.Now}
	why, err := s.oscillationGuard(context.Background(), plan, time.Now())
	if err != nil || !strings.Contains(why, "2 consecutive rollbacks") {
		t.Fatalf("why=%q err=%v", why, err)
	}
}

func TestPreviewDropsCandidatesExcludedForTheWorkload(t *testing.T) {
	store := NewMemoryActionResultStore()
	t0 := time.Now().Add(-3 * time.Hour)
	for i, id := range []string{"m1", "m2"} {
		r := moveRes(id, "w2", t0.Add(time.Duration(i)*time.Hour), true, "DEGRADED")
		r.IdempotencyKey, r.WorkloadKey = id, "tr-1"
		r.Target = types.ActionTarget{Namespace: "ml", Name: "pod"}
		_ = store.Put(context.Background(), r)
	}
	kept, lines := filterRollbackExcluded(context.Background(), store, "tr-1", "ml/pod", []string{"w1", "w2", "w3"})
	if strings.Join(kept, ",") != "w1,w3" || len(lines) != 1 || !strings.Contains(lines[0], "w2") {
		t.Fatalf("kept=%v lines=%v", kept, lines)
	}
	kept, _ = filterRollbackExcluded(context.Background(), nil, "tr-1", "ml/pod", []string{"w1", "w2"})
	if len(kept) != 2 {
		t.Fatalf("no move store: candidates unchanged: %v", kept)
	}
}
