// Package operatorfacade — v2.12 안티 진동(workload 단위)과 DEGRADED 뒤 1회 역이동.
//
// 워크로드 키는 파드 이름이 아니라 trace_id 다(이동된 파드는 이름이 바뀌지만 trace 는 그대로).
// 규칙:
//   - 동결: 롤백한(또는 롤백이 필요했던) 워크로드는 FrozenUntil 까지 이동하지 않는다.
//   - 최소 체류: 마지막 이동 완료 뒤 MinDwell 안에는 다시 이동하지 않는다.
//   - 되돌아가기 금지: 마지막 이동의 출발 노드로는 NoMoveBackWindow 안에 이동하지 않는다.
//
// 롤백(cause=rollback)은 위 규칙에서 제외되며, 롤백 자체는 다시 롤백하지 않는다.
package operatorfacade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

const (
	rollbackCause      = "rollback"
	paramRollbackOf    = "rollback_of"
	defaultMinDwell    = 15 * time.Minute
	defaultNoMoveBack  = 30 * time.Minute
	defaultFreezeAfter = 30 * time.Minute
)

// workloadMoveStore 는 워크로드 키별 이동 기록을 조회한다.
type workloadMoveStore interface {
	ListWorkloadMoves(ctx context.Context, namespace, workloadKey string) ([]*types.ActionResultV1, error)
}

// actionAccepter 는 ActionPlan 을 pending 으로 영속 접수한다(worker 가 실행).
type actionAccepter interface {
	Accept(ctx context.Context, plan *types.ActionPlanV1, pending *types.ActionResultV1) (*types.ActionResultV1, bool, error)
}

// ReturnChecker 는 소스 노드로 되돌아갈 수 있는지(용량·마운트) 확인한다.
type ReturnChecker interface {
	CanReturn(ctx context.Context, namespace, pod, node, pvc string) (bool, string)
}

func workloadKey(plan *types.ActionPlanV1) string {
	if t := strings.TrimSpace(plan.TraceID); t != "" {
		return "trace:" + t
	}
	return "pod-uid:" + stringParameter(plan.Parameters, "target_uid")
}

func isRollbackPlan(plan *types.ActionPlanV1) bool {
	return stringParameter(plan.Parameters, paramRollbackOf) != ""
}

func (s MigrationClosedLoop) minDwell() time.Duration {
	if s.MinDwell > 0 {
		return s.MinDwell
	}
	return defaultMinDwell
}

func (s MigrationClosedLoop) noMoveBack() time.Duration {
	if s.NoMoveBackWindow > 0 {
		return s.NoMoveBackWindow
	}
	return defaultNoMoveBack
}

func (s MigrationClosedLoop) freezeWindow() time.Duration {
	if s.FreezeWindow > 0 {
		return s.FreezeWindow
	}
	return defaultFreezeAfter
}

// movedResult 는 실제로 워크로드를 옮긴(또는 옮긴 뒤 롤백 판정된) 결과인지다.
func movedResult(r *types.ActionResultV1) bool {
	switch r.Status {
	case types.ActionResultSucceeded, types.ActionResultRollbackNotSupported, types.ActionResultRollbackPending,
		types.ActionResultRolledBack, types.ActionResultRollbackFailed:
		return r.MovedTo != ""
	}
	return false
}

// oscillationGuard 는 이 이동이 진동 규칙에 걸리면 사유를 돌려준다(빈 문자열이면 통과).
func (s MigrationClosedLoop) oscillationGuard(ctx context.Context, plan *types.ActionPlanV1, now time.Time) (string, error) {
	if isRollbackPlan(plan) {
		return "", nil
	}
	store, ok := s.Results.(workloadMoveStore)
	if !ok {
		return "", nil
	}
	key := workloadKey(plan)
	moves, err := store.ListWorkloadMoves(ctx, plan.Target.Namespace, key)
	if err != nil {
		return "", err
	}
	// 동결이 가장 강한 규칙이므로 먼저 전부 확인한다.
	for _, r := range moves {
		if r != nil && r.ActionID != plan.ActionID && r.FrozenUntil.After(now) {
			return fmt.Sprintf("workload %s is frozen until %s after a degraded move (action %s)", key, r.FrozenUntil.UTC().Format(time.RFC3339), r.ActionID), nil
		}
	}
	// v2.13 보고서: 같은 후보에서 연속 2회 롤백된 워크로드는 그 후보로 옮기지 않는다(다음 순위 후보로).
	if why, ok := excludedAfterRollbacks(moves)[strings.TrimSpace(plan.Target.NodeName)]; ok {
		return fmt.Sprintf("workload %s: candidate %s %s — choose the next-ranked candidate", key, plan.Target.NodeName, why), nil
	}
	for _, r := range moves {
		if r == nil || r.ActionID == plan.ActionID || !movedResult(r) || r.CompletedAt.IsZero() {
			continue
		}
		age := now.Sub(r.CompletedAt)
		if age < s.minDwell() {
			return fmt.Sprintf("workload %s moved to %s %s ago (< min time on node %s)", key, r.MovedTo, age.Round(time.Second), s.minDwell()), nil
		}
		if r.MovedFrom != "" && strings.TrimSpace(plan.Target.NodeName) == r.MovedFrom && age < s.noMoveBack() {
			return fmt.Sprintf("workload %s left %s %s ago; no move back within %s", key, r.MovedFrom, age.Round(time.Second), s.noMoveBack()), nil
		}
	}
	return "", nil
}

func rollbackActionID(original string) string {
	digest := sha256.Sum256([]byte(original + ":rollback"))
	return "migration-rb-" + hex.EncodeToString(digest[:10])
}

// buildRollbackPlan 은 이동된 파드를 원래 소스 노드로 되돌리는 plan 이다.
func buildRollbackPlan(plan *types.ActionPlanV1) (*types.ActionPlanV1, error) {
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	if migrated == "" {
		return nil, fmt.Errorf("migrated pod name is unknown")
	}
	params := map[string]interface{}{
		"source_node":        plan.Target.NodeName,
		"pvc":                stringParameter(plan.Parameters, "pvc"),
		"cause":              rollbackCause,
		paramRollbackOf:      plan.ActionID,
		paramTriggerResource: stringParameter(plan.Parameters, paramTriggerResource),
	}
	if v := stringParameter(plan.Parameters, "required_tier"); v != "" {
		params["required_tier"] = v
	}
	return &types.ActionPlanV1{
		ActionID:        rollbackActionID(plan.ActionID),
		APIVersion:      types.ActionAPIVersionV1,
		ActionType:      types.ActionTypeMigration,
		Target:          types.ActionTarget{Kind: "Pod", Namespace: plan.Target.Namespace, Name: migrated, NodeName: sourceNode(plan)},
		TraceID:         plan.TraceID,
		ContextID:       plan.ContextID,
		ContextRevision: plan.ContextRevision,
		IdempotencyKey:  plan.IdempotencyKey + ":rollback",
		Parameters:      params,
	}, nil
}

// decideRollback 은 DEGRADED 결과에 대해 1회 역이동을 접수하고 결과 상태·증거를 채운다.
func (s MigrationClosedLoop) decideRollback(ctx context.Context, plan *types.ActionPlanV1, result *types.ActionResultV1) {
	result.RollbackRequired = true
	result.FrozenUntil = s.now().Add(s.freezeWindow())
	if !s.RollbackEnabled {
		result.Status = types.ActionResultRollbackNotSupported
		result.Evidence = append(result.Evidence, "performance degraded; rollback is disabled (MIGRATION_ROLLBACK_ENABLED=false)")
		return
	}
	src := sourceNode(plan)
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	if s.ReturnCheck == nil {
		result.Status = types.ActionResultRollbackFailed
		result.Evidence = append(result.Evidence, "performance degraded; rollback not attempted: return check is not configured")
		return
	}
	if ok, reason := s.ReturnCheck.CanReturn(ctx, plan.Target.Namespace, migrated, src, stringParameter(plan.Parameters, "pvc")); !ok {
		result.Status = types.ActionResultRollbackFailed
		result.Evidence = append(result.Evidence, "performance degraded; rollback to "+src+" not possible: "+reason)
		return
	}
	acc, ok := s.Results.(actionAccepter)
	if !ok {
		result.Status = types.ActionResultRollbackFailed
		result.Evidence = append(result.Evidence, "performance degraded; rollback not attempted: action store cannot accept plans")
		return
	}
	rb, err := buildRollbackPlan(plan)
	if err == nil {
		_, _, err = acc.Accept(ctx, rb, pendingResultFor(rb, s.now()))
	}
	if err != nil {
		result.Status = types.ActionResultRollbackFailed
		result.Evidence = append(result.Evidence, "performance degraded; rollback could not be queued: "+err.Error())
		return
	}
	result.Status = types.ActionResultRollbackPending
	result.RollbackActionID = rb.ActionID
	result.Evidence = append(result.Evidence, fmt.Sprintf("performance degraded; rollback %s queued: %s -> %s (capacity and mount checked)", rb.ActionID, plan.Target.NodeName, src))
	logP(plan.TraceID, "P6", "rollback queued action=%s rollback_action=%s pod=%s/%s to=%s", plan.ActionID, rb.ActionID, plan.Target.Namespace, migrated, src)
}

// rollbackOutcomeStore 는 원 Action 의 롤백 결과를 갱신한다(종료 상태 덮어쓰기 금지의 명시적 예외).
type rollbackOutcomeStore interface {
	GetResultByActionID(ctx context.Context, actionID string) (*types.ActionResultV1, error)
	Put(ctx context.Context, result *types.ActionResultV1) error
}

// completeRollback 은 역이동 plan 이 끝났을 때 원 Action 결과를 rolled_back/rollback_failed 로 갱신하고
// 워크로드를 동결한다.
func (s MigrationClosedLoop) completeRollback(ctx context.Context, plan *types.ActionPlanV1, rb *types.ActionResultV1) {
	originalID := stringParameter(plan.Parameters, paramRollbackOf)
	store, ok := s.Results.(rollbackOutcomeStore)
	if originalID == "" || !ok {
		return
	}
	original, err := store.GetResultByActionID(ctx, originalID)
	if err != nil || original == nil {
		logP(plan.TraceID, "P6", "rollback %s finished but original action %s not found: %v", plan.ActionID, originalID, err)
		return
	}
	updated := cloneResult(original)
	if rb.Status == types.ActionResultSucceeded || rb.Status == types.ActionResultRollbackNotSupported {
		updated.Status = types.ActionResultRolledBack
		updated.Evidence = append(updated.Evidence, fmt.Sprintf("rollback %s completed: workload back on %s", plan.ActionID, plan.Target.NodeName))
	} else {
		updated.Status = types.ActionResultRollbackFailed
		updated.Evidence = append(updated.Evidence, fmt.Sprintf("rollback %s ended %s: %s", plan.ActionID, rb.Status, rb.Error))
	}
	updated.FrozenUntil = s.now().Add(s.freezeWindow())
	if err := store.Put(ctx, updated); err != nil {
		logP(plan.TraceID, "P6", "rollback %s: original %s update failed: %v", plan.ActionID, originalID, err)
		return
	}
	logP(plan.TraceID, "P6", "migration result status=%s effect=%s action=%s rollback_action=%s frozen_until=%s", updated.Status, updated.Effect.Classification, originalID, plan.ActionID, updated.FrozenUntil.UTC().Format(time.RFC3339))
}

// rollbackStreakLimit 은 보고서 "연속 2회 롤백 시 다음 순위 후보로 전환"의 횟수다.
const rollbackStreakLimit = 2

// excludedAfterRollbacks 는 워크로드 이동 이력에서 연속 rollbackStreakLimit 회 롤백된 후보(목적지 노드)와 사유다.
// 완료 시각 순으로 보며, 성공 판정(IMPROVED)이 나오면 모든 후보의 연속 횟수를 0 으로 되돌린다. 롤백 이동 자체는 세지 않는다.
func excludedAfterRollbacks(moves []*types.ActionResultV1) map[string]string {
	ms := make([]*types.ActionResultV1, 0, len(moves))
	for _, r := range moves {
		if r != nil && !r.CompletedAt.IsZero() && r.MovedTo != "" && !strings.HasPrefix(r.ActionID, "migration-rb-") {
			ms = append(ms, r)
		}
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].CompletedAt.Before(ms[j].CompletedAt) })
	streak := map[string]int{}
	for _, r := range ms {
		switch {
		case r.Effect.Classification == types.EffectImproved:
			streak = map[string]int{}
		case r.RollbackRequired:
			streak[r.MovedTo]++
		}
	}
	out := map[string]string{}
	for node, n := range streak {
		if n >= rollbackStreakLimit {
			out[node] = fmt.Sprintf("excluded after %d consecutive rollbacks", n)
		}
	}
	return out
}
