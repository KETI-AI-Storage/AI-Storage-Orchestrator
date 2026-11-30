// Package operatorfacade는 Kubernetes ConfigMap 기반 ActionResult 저장소를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package operatorfacade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const actionResultConfigMapLabel = "keti.apollo/action-result"
const actionResultConfigMapDataKey = "action-result.json"
const actionPlanConfigMapDataKey = "action-plan.json"

// ErrActionResultNotFound 는 action_id 의 ActionResult 가 저장소에 없다는 뜻이다(errors.Is 로 판별).
// 이것만 "아직 종료 아님"으로 해석하고, 그 밖의 조회 오류는 종료 여부를 모르는 것으로 다룬다(fail-closed).
var ErrActionResultNotFound = errors.New("action result not found")

// ErrPlanContextRevisionRegression 은 저장된 plan 보다 낮은 context_revision 으로 덮어쓰려 했다는 뜻이다.
// 낮은 revision 을 쥔 writer 는 이미 지난 Context 를 보고 있으므로(늦게 도착한 중복 종결 등) 쓰기를 거절하고
// 저장된 plan 을 그대로 둔다.
var ErrPlanContextRevisionRegression = errors.New("action plan context_revision regression")

// ConfigMapActionResultStore는 action_id와 idempotency_key를 ConfigMap에 영속 저장한다.
type ConfigMapActionResultStore struct {
	client kubernetes.Interface
}

// Accept는 ActionPlan과 pending ActionResult를 하나의 ConfigMap에 원자적으로 접수한다.
func (s *ConfigMapActionResultStore) Accept(ctx context.Context, plan *types.ActionPlanV1, pending *types.ActionResultV1) (*types.ActionResultV1, bool, error) {
	if s == nil || s.client == nil {
		return nil, false, fmt.Errorf("configmap action result store is not configured")
	}
	if plan == nil || pending == nil || plan.ActionID == "" || plan.IdempotencyKey == "" || plan.Target.Namespace == "" {
		return nil, false, fmt.Errorf("action_id, idempotency_key, and target namespace are required")
	}
	if previous, err := s.GetByIdempotencyKey(ctx, plan.IdempotencyKey); err != nil {
		return nil, false, err
	} else if previous != nil {
		return previous, false, nil
	}
	planPayload, err := json.Marshal(plan)
	if err != nil {
		return nil, false, err
	}
	resultPayload, err := json.Marshal(pending)
	if err != nil {
		return nil, false, err
	}
	configMaps := s.client.CoreV1().ConfigMaps(plan.Target.Namespace)
	item := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: actionResultConfigMapName(plan.ActionID), Labels: map[string]string{actionResultConfigMapLabel: "true", "keti.apollo/action-id": plan.ActionID}},
		Data:       map[string]string{actionPlanConfigMapDataKey: string(planPayload), actionResultConfigMapDataKey: string(resultPayload)},
	}
	created, err := configMaps.Create(ctx, item, metav1.CreateOptions{})
	if err == nil {
		result, decodeErr := decodeActionResult(created)
		return result, true, decodeErr
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, false, err
	}
	existing, getErr := configMaps.Get(ctx, item.Name, metav1.GetOptions{})
	if getErr != nil {
		return nil, false, getErr
	}
	result, decodeErr := decodeActionResult(existing)
	return result, false, decodeErr
}

// NewConfigMapActionResultStore는 운영 경로용 ConfigMap ActionResult 저장소를 생성한다.
func NewConfigMapActionResultStore(client kubernetes.Interface) *ConfigMapActionResultStore {
	return &ConfigMapActionResultStore{client: client}
}

// GetByIdempotencyKey는 모든 ActionResult ConfigMap에서 동일 key의 결과를 조회한다.
func (s *ConfigMapActionResultStore) GetByIdempotencyKey(ctx context.Context, key string) (*types.ActionResultV1, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap action result store is not configured")
	}
	items, err := s.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: actionResultConfigMapLabel + "=true"})
	if err != nil {
		return nil, err
	}
	for index := range items.Items {
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr == nil && result.IdempotencyKey == key {
			return result, nil
		}
	}
	return nil, nil
}

// Put은 ActionResult와 포함된 outbox를 하나의 ConfigMap payload로 원자적으로 저장한다.
func (s *ConfigMapActionResultStore) Put(ctx context.Context, result *types.ActionResultV1) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("configmap action result store is not configured")
	}
	if result == nil || strings.TrimSpace(result.IdempotencyKey) == "" || strings.TrimSpace(result.ActionID) == "" || strings.TrimSpace(result.Target.Namespace) == "" {
		return fmt.Errorf("action_id, idempotency_key, and target namespace are required")
	}
	name := actionResultConfigMapName(result.ActionID)
	configMaps := s.client.CoreV1().ConfigMaps(result.Target.Namespace)
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		item, err := configMaps.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			payload, marshalErr := json.Marshal(result)
			if marshalErr != nil {
				return marshalErr
			}
			_, createErr := configMaps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{actionResultConfigMapLabel: "true", "keti.apollo/action-id": result.ActionID}}, Data: map[string]string{actionResultConfigMapDataKey: string(payload)}}, metav1.CreateOptions{})
			return createErr
		}
		if err != nil {
			return err
		}
		stored, decodeErr := decodeActionResult(item)
		if decodeErr != nil && item.Data[actionResultConfigMapDataKey] != "" {
			return decodeErr
		}
		merged := mergeActionResult(stored, result)
		payload, marshalErr := json.Marshal(merged)
		if marshalErr != nil {
			return marshalErr
		}
		if item.Data == nil {
			item.Data = map[string]string{}
		}
		item.Data[actionResultConfigMapDataKey] = string(payload)
		_, updateErr := configMaps.Update(ctx, item, metav1.UpdateOptions{})
		return updateErr
	})
}

func mergeActionResult(stored, incoming *types.ActionResultV1) *types.ActionResultV1 {
	if stored == nil {
		return cloneResult(incoming)
	}
	if !actionResultIsTerminal(stored.Status) {
		return cloneResult(incoming)
	}
	if isRollbackOutcomeOf(stored, incoming) {
		// 롤백 흐름의 정상 전이(rollback_pending → rolled_back/rollback_failed): 결과는 새 값,
		// outbox 는 전달 상태가 되돌아가지 않게 병합한다.
		merged := cloneResult(incoming)
		merged.Outbox = mergeOutboxEntries(stored.Outbox, incoming.Outbox)
		return merged
	}
	merged := cloneResult(stored)
	merged.Outbox = mergeOutboxEntries(stored.Outbox, incoming.Outbox)
	return merged
}

func mergeOutboxEntries(stored, incoming []types.ActionOutboxEntry) []types.ActionOutboxEntry {
	merged := append([]types.ActionOutboxEntry(nil), stored...)
	indexes := make(map[string]int, len(merged))
	for index := range merged {
		indexes[merged[index].EventID] = index
	}
	for _, candidate := range incoming {
		index, exists := indexes[candidate.EventID]
		if !exists {
			indexes[candidate.EventID] = len(merged)
			merged = append(merged, candidate)
			continue
		}
		current := merged[index]
		if outboxStatusRank(candidate.Status) > outboxStatusRank(current.Status) ||
			(outboxStatusRank(candidate.Status) == outboxStatusRank(current.Status) && candidate.Attempts > current.Attempts) {
			merged[index] = candidate
		}
	}
	return merged
}

// actionResultIsTerminal 은 저장된 결과를 덮어쓰지 못하는 종료 상태인지다(executedTerminal 과 같은 판정 +
// 그 밖의 비실행 종료 상태). rollback_pending 도 종료다 — 늦게 도착한 중복 종결(failed 등)이 덮으면 outbox 가
// 다시 pending 이 되어 피드백이 재전송되므로. rollback_pending 에서 나가는 길은 isRollbackOutcomeOf 하나뿐이다.
func actionResultIsTerminal(status types.ActionResultStatus) bool {
	return status != "" && status != types.ActionResultPending && status != types.ActionResultRunning
}

// isRollbackOutcomeOf 는 incoming 이 저장된 rollback_pending 의 롤백 결과(completeRollback 이 쓰는
// rolled_back/rollback_failed, 같은 rollback action)인지다. RollbackActionID 가 비었거나 다르면 롤백 결과가
// 아니다 — decideRollback 을 다시 돌린 늦은 pass 의 rollback_failed 는 RollbackActionID 가 비어 있다.
func isRollbackOutcomeOf(stored, incoming *types.ActionResultV1) bool {
	if stored == nil || incoming == nil || stored.Status != types.ActionResultRollbackPending {
		return false
	}
	if incoming.Status != types.ActionResultRolledBack && incoming.Status != types.ActionResultRollbackFailed {
		return false
	}
	return incoming.RollbackActionID != "" && incoming.RollbackActionID == stored.RollbackActionID
}

func outboxStatusRank(status string) int {
	switch status {
	case "delivered", "dead-letter":
		return 3
	case "retry":
		return 2
	case "pending":
		return 1
	default:
		return 0
	}
}

// PutPlan은 ActionPlan을 같은 action_id의 ConfigMap에 저장한다. 저장된 plan 보다 context_revision 이 낮으면
// 거절한다(ErrPlanContextRevisionRegression, 저장된 plan 유지). 같거나 높으면 그대로 쓴다.
func (s *ConfigMapActionResultStore) PutPlan(ctx context.Context, plan *types.ActionPlanV1) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("configmap action result store is not configured")
	}
	if plan == nil || plan.ActionID == "" || plan.Target.Namespace == "" {
		return fmt.Errorf("action_id and target namespace are required")
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	configMaps := s.client.CoreV1().ConfigMaps(plan.Target.Namespace)
	name := actionResultConfigMapName(plan.ActionID)
	item, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = configMaps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{actionResultConfigMapLabel: "true", "keti.apollo/action-id": plan.ActionID}}, Data: map[string]string{actionPlanConfigMapDataKey: string(payload)}}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if raw := item.Data[actionPlanConfigMapDataKey]; raw != "" {
		var stored types.ActionPlanV1
		if json.Unmarshal([]byte(raw), &stored) == nil && stored.ContextRevision > plan.ContextRevision {
			return fmt.Errorf("%w: action %s stored context_revision %d, refused %d", ErrPlanContextRevisionRegression, plan.ActionID, stored.ContextRevision, plan.ContextRevision)
		}
	}
	if item.Data == nil {
		item.Data = map[string]string{}
	}
	item.Data[actionPlanConfigMapDataKey] = string(payload)
	// Update 는 읽은 resourceVersion 기준이라 사이에 다른 writer 가 올렸으면 Conflict 로 실패한다(검사-쓰기 원자성).
	_, err = configMaps.Update(ctx, item, metav1.UpdateOptions{})
	return err
}

// GetPlanByActionID는 action_id로 영속 ActionPlan을 조회한다.
func (s *ConfigMapActionResultStore) GetPlanByActionID(ctx context.Context, actionID string) (*types.ActionPlanV1, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	for index := range items.Items {
		var plan types.ActionPlanV1
		if items.Items[index].Labels["keti.apollo/action-id"] == actionID && json.Unmarshal([]byte(items.Items[index].Data[actionPlanConfigMapDataKey]), &plan) == nil {
			return &plan, nil
		}
	}
	return nil, fmt.Errorf("action plan not found: %s", actionID)
}

// GetPlanByIdempotencyKey는 idempotency_key로 영속 ActionPlan을 조회한다.
func (s *ConfigMapActionResultStore) GetPlanByIdempotencyKey(ctx context.Context, key string) (*types.ActionPlanV1, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	for index := range items.Items {
		var plan types.ActionPlanV1
		if json.Unmarshal([]byte(items.Items[index].Data[actionPlanConfigMapDataKey]), &plan) == nil && plan.IdempotencyKey == key {
			return &plan, nil
		}
	}
	return nil, fmt.Errorf("action plan not found for idempotency key: %s", key)
}

// GetResultByActionID는 action_id로 영속 ActionResult를 조회한다.
func (s *ConfigMapActionResultStore) GetResultByActionID(ctx context.Context, actionID string) (*types.ActionResultV1, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	for index := range items.Items {
		if items.Items[index].Labels["keti.apollo/action-id"] != actionID {
			continue
		}
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr == nil {
			return result, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrActionResultNotFound, actionID)
}

// ListInFlight는 재시작 뒤 polling을 재개할 실행 중 ActionResult를 반환한다.
func (s *ConfigMapActionResultStore) ListInFlight(ctx context.Context) ([]*types.ActionResultV1, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]*types.ActionResultV1, 0)
	for index := range items.Items {
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr == nil && (result.Status == types.ActionResultPending || result.Status == types.ActionResultRunning) {
			results = append(results, result)
		}
	}
	return results, nil
}

// ListPendingOutbox는 전달 대기 또는 재시도 중인 outbox가 있는 결과를 반환한다.
func (s *ConfigMapActionResultStore) ListPendingOutbox(ctx context.Context, now time.Time) ([]*types.ActionResultV1, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]*types.ActionResultV1, 0)
	for index := range items.Items {
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr != nil {
			continue
		}
		for _, entry := range result.Outbox {
			if entry.Status != "delivered" && entry.Status != "dead-letter" && !entry.NextAttemptAt.After(now) {
				results = append(results, result)
				break
			}
		}
	}
	return results, nil
}

func (s *ConfigMapActionResultStore) list(ctx context.Context) (*corev1.ConfigMapList, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap action result store is not configured")
	}
	return s.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: actionResultConfigMapLabel + "=true"})
}

// GetMigrationCooldown은 namespace·target·원인의 유효 cooldown 결과를 조회한다.
func (s *ConfigMapActionResultStore) GetMigrationCooldown(ctx context.Context, namespace, target, cause string, now time.Time) (*types.ActionResultV1, error) {
	items, err := s.client.CoreV1().ConfigMaps(namespace).List(ctx, metav1.ListOptions{LabelSelector: actionResultConfigMapLabel + "=true"})
	if err != nil {
		return nil, err
	}
	key := migrationCooldownKey(namespace, target, cause)
	for index := range items.Items {
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr == nil && result.CooldownKey == key && result.CooldownUntil.After(now) {
			return result, nil
		}
	}
	return nil, nil
}

// ListWorkloadMoves 는 namespace 안에서 워크로드 키가 같은 결과를 반환한다(안티 진동).
func (s *ConfigMapActionResultStore) ListWorkloadMoves(ctx context.Context, namespace, workloadKey string) ([]*types.ActionResultV1, error) {
	items, err := s.client.CoreV1().ConfigMaps(namespace).List(ctx, metav1.ListOptions{LabelSelector: actionResultConfigMapLabel + "=true"})
	if err != nil {
		return nil, err
	}
	out := make([]*types.ActionResultV1, 0)
	for index := range items.Items {
		result, decodeErr := decodeActionResult(&items.Items[index])
		if decodeErr == nil && result.WorkloadKey == workloadKey {
			out = append(out, result)
		}
	}
	return out, nil
}

func actionResultConfigMapName(actionID string) string {
	digest := sha256.Sum256([]byte(actionID))
	return "keti-action-" + hex.EncodeToString(digest[:12])
}

func decodeActionResult(item *corev1.ConfigMap) (*types.ActionResultV1, error) {
	var result types.ActionResultV1
	if item == nil || item.Data[actionResultConfigMapDataKey] == "" {
		return nil, fmt.Errorf("action result configmap payload missing")
	}
	if err := json.Unmarshal([]byte(item.Data[actionResultConfigMapDataKey]), &result); err != nil {
		return nil, err
	}
	return &result, nil
}
