// Package operatorfacade — v2.13 item 7: loadbalance 이동을 migration closed loop 로 실행한다.
//
// loadbalance 가 정한 이동(파드, 출발, 도착) 하나를 정책 엔진 migration 과 같은 ActionPlan 으로 만들어 Facade.Submit
// (영속 pending → MigrationActionWorker → MigrationClosedLoop: cooldown·워크로드 안티 진동·P2/P3/P7·실행·P6 판정·롤백)
// 으로 접수하고, ActionResult 가 최종 상태가 될 때까지 지켜본다. succeeded 일 때만 성공이다.
//
// closed loop 가 요구하는 것(정책 엔진 buildMigrationActionPlan 과 같다): 파드 어노테이션 trace-id, context-id,
// context-revision(>=1), 붙은 PVC 정확히 1개, bare 또는 Job 소유 파드. 아니면 이동하지 않고 skipped + 사유.
package operatorfacade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	contextIDAnnotation       = "keti.apollo/context-id"
	contextRevisionAnnotation = "keti.apollo/context-revision"
	loadbalanceCause          = "loadbalance"
)

// ActionSubmitter 는 ActionPlan 영속 접수와 결과 조회다(*Facade).
type ActionSubmitter interface {
	Submit(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error)
	GetActionResult(ctx context.Context, actionID string) (*types.ActionResultV1, error)
}

// LoadbalanceMoves 는 controller.LoadbalanceMoveExecutor 구현이다.
type LoadbalanceMoves struct {
	Kube    kubernetes.Interface
	Usage   UsageReader
	Actions ActionSubmitter
	// PollInterval 은 ActionResult 조회 주기(기본 2s), Deadline 은 한 이동을 기다리는 최대 시간(기본 15m —
	// migration polling deadline 5m + P6 after-wait 여유).
	PollInterval time.Duration
	Deadline     time.Duration
}

func (m LoadbalanceMoves) pollInterval() time.Duration {
	if m.PollInterval > 0 {
		return m.PollInterval
	}
	return 2 * time.Second
}

func (m LoadbalanceMoves) deadline() time.Duration {
	if m.Deadline > 0 {
		return m.Deadline
	}
	return 15 * time.Minute
}

type closedLoopPodInfo struct {
	trace, contextID string
	revision         int64
	pvc              string
}

// closedLoopEligible 는 파드가 migration closed loop 로 옮겨질 수 있는지와 그 근거다.
func closedLoopEligible(p *corev1.Pod) (closedLoopPodInfo, string) {
	var info closedLoopPodInfo
	if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
		return info, fmt.Sprintf("pod is not running (phase %s)", p.Status.Phase)
	}
	if owner := metav1.GetControllerOf(p); owner != nil && owner.Kind != "Job" {
		return info, fmt.Sprintf("owned by %s/%s (migration supports bare or Job pods only)", owner.Kind, owner.Name)
	}
	info.trace = strings.TrimSpace(p.Annotations[TraceIDAnnotation])
	if info.trace == "" {
		return info, "no keti.apollo/trace-id annotation (closed loop needs a trace)"
	}
	info.contextID = strings.TrimSpace(p.Annotations[contextIDAnnotation])
	if info.contextID == "" {
		return info, "no keti.apollo/context-id annotation"
	}
	rev, err := strconv.ParseInt(strings.TrimSpace(p.Annotations[contextRevisionAnnotation]), 10, 64)
	if err != nil || rev < 1 {
		return info, "keti.apollo/context-revision annotation missing or invalid"
	}
	info.revision = rev
	var claims []string
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && strings.TrimSpace(v.PersistentVolumeClaim.ClaimName) != "" {
			claims = append(claims, v.PersistentVolumeClaim.ClaimName)
		}
	}
	if len(claims) != 1 {
		return info, fmt.Sprintf("closed loop migration needs exactly one PVC (pod has %d)", len(claims))
	}
	info.pvc = claims[0]
	return info, ""
}

// MovablePods 는 노드의 closed loop 이동 가능 파드를 실측 CPU 내림차순(미측정은 뒤, 이름순)으로 돌려준다.
func (m LoadbalanceMoves) MovablePods(ctx context.Context, node, namespace string) ([]controller.MovablePod, map[string]string) {
	skipped := map[string]string{}
	if m.Kube == nil {
		skipped["*"] = "kubernetes client is not configured"
		return nil, skipped
	}
	list, err := m.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		skipped["*"] = fmt.Sprintf("list pods on %s: %v", node, err)
		return nil, skipped
	}
	var out []controller.MovablePod
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.NodeName != node {
			continue
		}
		if _, why := closedLoopEligible(p); why != "" {
			skipped[p.Namespace+"/"+p.Name] = why
			continue
		}
		mp := controller.MovablePod{Namespace: p.Namespace, Name: p.Name}
		if m.Usage != nil {
			if u, err := m.Usage.PodUsage(ctx, p.Namespace, p.Name); err == nil {
				v := u.CPUMilli
				mp.CPUMilli = &v
			}
		}
		out = append(out, mp)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.CPUMilli == nil) != (b.CPUMilli == nil) {
			return a.CPUMilli != nil
		}
		if a.CPUMilli != nil && *a.CPUMilli != *b.CPUMilli {
			return *a.CPUMilli > *b.CPUMilli
		}
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	return out, skipped
}

func loadbalanceActionID(jobID string, cycle int, uid string) string {
	d := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", jobID, cycle, uid)))
	return "migration-lb-" + hex.EncodeToString(d[:12])
}

// buildPlan 은 이동 한 건의 migration ActionPlan 이다(정책 엔진 buildMigrationActionPlan 과 같은 필드).
func (m LoadbalanceMoves) buildPlan(ctx context.Context, move controller.LoadbalanceMove) (*types.ActionPlanV1, string, error) {
	if m.Kube == nil {
		return nil, "", fmt.Errorf("kubernetes client is not configured")
	}
	mp := move.Plan
	p, err := m.Kube.CoreV1().Pods(mp.PodNamespace).Get(ctx, mp.PodName, metav1.GetOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("get pod %s/%s: %v", mp.PodNamespace, mp.PodName, err)
	}
	if p.Spec.NodeName != mp.SourceNode {
		return nil, "", fmt.Errorf("pod %s/%s is on %q, not the planned source %s", mp.PodNamespace, mp.PodName, p.Spec.NodeName, mp.SourceNode)
	}
	info, why := closedLoopEligible(p)
	if why != "" {
		return nil, "", fmt.Errorf("%s", why)
	}
	params := map[string]interface{}{
		"source_node":      mp.SourceNode,
		"pvc":              info.pvc,
		"cause":            loadbalanceCause,
		"target_uid":       string(p.UID),
		"loadbalancing_id": move.JobID,
		"loadbalance_plan": mp.Reason,
	}
	if rt := strings.TrimSpace(move.TriggerResource); rt != "" {
		params["trigger_resource"] = rt
	}
	if tier := strings.TrimSpace(p.Labels["ai-storage-selected-tier"]); tier != "" {
		params["required_tier"], params["required_tier_source"] = tier, "pod.label.ai-storage-selected-tier"
	}
	return &types.ActionPlanV1{
		ActionID:        loadbalanceActionID(move.JobID, move.Cycle, string(p.UID)),
		APIVersion:      types.ActionAPIVersionV1,
		ActionType:      types.ActionTypeMigration,
		Target:          types.ActionTarget{Kind: "Pod", Namespace: p.Namespace, Name: p.Name, NodeName: mp.TargetNode},
		TraceID:         info.trace,
		ContextID:       info.contextID,
		ContextRevision: info.revision,
		IdempotencyKey:  fmt.Sprintf("loadbalance:%s:%d:%s", move.JobID, move.Cycle, p.UID),
		DryRun:          false,
		Parameters:      params,
	}, info.trace, nil
}

func terminalAction(s types.ActionResultStatus) bool {
	switch s {
	case types.ActionResultPending, types.ActionResultRunning, types.ActionResultRollbackPending, "":
		return false
	}
	return true
}

func resultReason(r *types.ActionResultV1) string {
	if r == nil {
		return ""
	}
	parts := []string{}
	if strings.TrimSpace(r.Error) != "" {
		parts = append(parts, r.Error)
	}
	parts = append(parts, r.Evidence...)
	return strings.Join(parts, "; ")
}

// ExecuteMove 는 이동을 closed loop 로 접수하고 최종 상태까지 기다린다.
func (m LoadbalanceMoves) ExecuteMove(ctx context.Context, move controller.LoadbalanceMove) controller.LoadbalanceMoveOutcome {
	plan, trace, err := m.buildPlan(ctx, move)
	if err != nil {
		return controller.LoadbalanceMoveOutcome{Status: "skipped", Reason: "not movable through the migration closed loop: " + err.Error()}
	}
	out := m.submitAndWait(ctx, plan, trace, fmt.Sprintf("loadbalance move submitted action_id=%s %s/%s %s -> %s (cause=%s)", plan.ActionID,
		plan.Target.Namespace, plan.Target.Name, move.Plan.SourceNode, move.Plan.TargetNode, loadbalanceCause))
	out.Namespace, out.PodName = plan.Target.Namespace, plan.Target.Name
	if out.From == "" {
		out.From = move.Plan.SourceNode
	}
	if out.To == "" {
		out.To = plan.Target.NodeName
	}
	return out
}

// submitAndWait 는 plan 을 접수하고 ActionResult 가 최종 상태가 될 때까지 기다린다(이동·롤백 공통).
func (m LoadbalanceMoves) submitAndWait(ctx context.Context, plan *types.ActionPlanV1, trace, submittedMsg string) controller.LoadbalanceMoveOutcome {
	out := controller.LoadbalanceMoveOutcome{ActionID: plan.ActionID, TraceID: trace}
	if m.Actions == nil {
		out.Status, out.Reason = "skipped", "migration closed loop action facade is not configured"
		return out
	}
	res, err := m.Actions.Submit(ctx, plan)
	if err != nil {
		out.Status, out.Reason = "skipped", "action submit rejected: "+err.Error()
		return out
	}
	logP(trace, "P6", "%s", submittedMsg)
	deadline := time.Now().Add(m.deadline())
	for res == nil || !terminalAction(res.Status) {
		if ctx.Err() != nil {
			out.Status, out.Reason = "not_finished", "loadbalancing cancelled while the migration action was in flight"
			return out
		}
		if !time.Now().Before(deadline) {
			st := "unknown"
			if res != nil {
				st = string(res.Status)
			}
			out.Status, out.Reason = "not_finished", fmt.Sprintf("migration action %s not finished within %s (last status %s)", plan.ActionID, m.deadline(), st)
			return out
		}
		select {
		case <-ctx.Done():
		case <-time.After(m.pollInterval()):
		}
		if r, gerr := m.Actions.GetActionResult(ctx, plan.ActionID); gerr == nil && r != nil {
			res = r
		}
	}
	out.Status, out.Reason = string(res.Status), resultReason(res)
	// 실제 출발/도착(같은 랙 대체로 목적지가 바뀌었을 수 있다). 결과에 없으면 호출자가 계획 값으로 채운다.
	out.From, out.To = res.MovedFrom, res.MovedTo
	out.Succeeded = res.Status == types.ActionResultSucceeded
	out.Moved = res.MovedTo != "" && res.Status != types.ActionResultRolledBack
	if out.Succeeded && res.MovedTo == "" {
		out.Moved = true // 이전 결과 형식(MovedTo 없음) — succeeded 는 이동 완료다.
	}
	out.FinishedAt = res.CompletedAt
	if out.FinishedAt.IsZero() {
		out.FinishedAt = time.Now()
	}
	return out
}

// RollbackMove 는 v2.13 bundle 1 loadbalance 롤백이다: DEGRADED 뒤 옮긴 파드(이름이 바뀌었을 수 있어 trace 와 지금 노드로
// 찾는다)를 출발 노드로 되돌리는 migration ActionPlan 을 rollback_of=<원 이동 id>, cause=rollback 으로 접수하고 끝까지 기다린다.
// migration 롤백 plan 과 같은 표시라 안티 진동 규칙에서 제외되고, 끝나면 원 이동 결과가 rolled_back/rollback_failed 가 된다.
func (m LoadbalanceMoves) RollbackMove(ctx context.Context, rb controller.LoadbalanceRollback) controller.LoadbalanceMoveOutcome {
	skip := func(why string) controller.LoadbalanceMoveOutcome {
		return controller.LoadbalanceMoveOutcome{Status: "skipped", TraceID: rb.TraceID, Reason: "not moved back through the migration closed loop: " + why,
			Namespace: rb.Namespace, PodName: rb.PodName, From: rb.From, To: rb.To}
	}
	if strings.TrimSpace(rb.OriginalActionID) == "" {
		return skip("original move action id is unknown (rollback_of required)")
	}
	if strings.TrimSpace(rb.TraceID) == "" || rb.TraceID == "-" {
		return skip("moved pod has no trace id (cannot find it after the move renamed it)")
	}
	if m.Kube == nil {
		return skip("kubernetes client is not configured")
	}
	list, err := m.Kube.CoreV1().Pods(rb.Namespace).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + rb.From})
	if err != nil {
		return skip(fmt.Sprintf("list pods on %s: %v", rb.From, err))
	}
	var pod *corev1.Pod
	for i := range list.Items {
		p := &list.Items[i]
		if p.Spec.NodeName == rb.From && strings.TrimSpace(p.Annotations[TraceIDAnnotation]) == rb.TraceID && p.DeletionTimestamp == nil {
			pod = p
			break
		}
	}
	if pod == nil {
		return skip(fmt.Sprintf("no pod with trace %s on %s in namespace %s", rb.TraceID, rb.From, rb.Namespace))
	}
	info, why := closedLoopEligible(pod)
	if why != "" {
		return skip(why)
	}
	plan := &types.ActionPlanV1{
		ActionID:        rollbackActionID(rb.OriginalActionID),
		APIVersion:      types.ActionAPIVersionV1,
		ActionType:      types.ActionTypeMigration,
		Target:          types.ActionTarget{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, NodeName: rb.To},
		TraceID:         info.trace,
		ContextID:       info.contextID,
		ContextRevision: info.revision,
		IdempotencyKey:  fmt.Sprintf("loadbalance:%s:rollback:%s", rb.JobID, rb.OriginalActionID),
		Parameters: map[string]interface{}{
			"source_node":      rb.From,
			"pvc":              info.pvc,
			"cause":            rollbackCause,
			paramRollbackOf:    rb.OriginalActionID,
			"target_uid":       string(pod.UID),
			"loadbalancing_id": rb.JobID,
		},
	}
	if tier := strings.TrimSpace(pod.Labels["ai-storage-selected-tier"]); tier != "" {
		plan.Parameters["required_tier"], plan.Parameters["required_tier_source"] = tier, "pod.label.ai-storage-selected-tier"
	}
	out := m.submitAndWait(ctx, plan, info.trace, fmt.Sprintf("loadbalance rollback submitted action_id=%s rollback_of=%s %s/%s %s -> %s (cause=%s)",
		plan.ActionID, rb.OriginalActionID, pod.Namespace, pod.Name, rb.From, rb.To, rollbackCause))
	out.Namespace, out.PodName, out.From, out.To = rb.Namespace, rb.PodName, rb.From, rb.To
	return out
}

var (
	_ controller.LoadbalanceMoveExecutor     = LoadbalanceMoves{}
	_ controller.LoadbalanceRollbackExecutor = LoadbalanceMoves{}
)
