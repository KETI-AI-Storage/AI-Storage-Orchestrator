package operatorfacade

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func lbPod(name, node string, ann map[string]string, pvcs ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ml", UID: k8stypes.UID("uid-" + name), Annotations: ann},
		Spec:   corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	for _, c := range pvcs {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: c, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c}}})
	}
	return p
}

func traced(trace string) map[string]string {
	return map[string]string{"keti.apollo/trace-id": trace, "keti.apollo/context-id": "ctx-" + trace, "keti.apollo/context-revision": "2"}
}

type lbPodCPU map[string]float64

func (u lbPodCPU) NodeUsage(ctx context.Context, node string) (NodeUsage, error) {
	return NodeUsage{}, nil
}
func (u lbPodCPU) PodUsage(ctx context.Context, ns, pod string) (PodUsage, error) {
	if v, ok := u[pod]; ok {
		return PodUsage{CPUMilli: v, Timestamp: time.Now()}, nil
	}
	return PodUsage{}, context.DeadlineExceeded
}

// fakeSubmitter 는 Facade.Submit/GetActionResult 대역이다. results 는 GET 마다 차례로 돌려준다.
type fakeSubmitter struct {
	mu       sync.Mutex
	plans    []*types.ActionPlanV1
	accepted types.ActionResultStatus
	results  []types.ActionResultV1
	gets     int
}

func (f *fakeSubmitter) Submit(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans = append(f.plans, plan)
	st := f.accepted
	if st == "" {
		st = types.ActionResultPending
	}
	return &types.ActionResultV1{ActionID: plan.ActionID, Status: st}, nil
}

func (f *fakeSubmitter) GetActionResult(ctx context.Context, id string) (*types.ActionResultV1, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.results[f.gets]
	if f.gets < len(f.results)-1 {
		f.gets++
	}
	r.ActionID = id
	return &r, nil
}

func TestLoadbalanceMovablePodsOnlyClosedLoopEligibleRankedByMeasuredCPU(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(
		lbPod("a", "w1", traced("ta"), "data-a"),
		lbPod("b", "w1", traced("tb"), "data-b"),
		lbPod("no-trace", "w1", nil, "data-c"),
		lbPod("no-pvc", "w1", traced("tn")),
		lbPod("other-node", "w2", traced("to"), "data-o"),
	)
	m := LoadbalanceMoves{Kube: kube, Usage: lbPodCPU{"a": 300, "b": 900}}
	pods, skipped := m.MovablePods(context.Background(), "w1", "")
	if len(pods) != 2 || pods[0].Name != "b" || pods[1].Name != "a" {
		t.Fatalf("pods = %+v, want b(900m) then a(300m)", pods)
	}
	if !strings.Contains(skipped["ml/no-trace"], "trace") || !strings.Contains(skipped["ml/no-pvc"], "PVC") {
		t.Fatalf("skipped = %+v", skipped)
	}
}

func TestLoadbalanceMoveGoesThroughActionPlanAndCountsOnlyFinishedSuccess(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a", "w1", traced("ta"), "data-a"))
	sub := &fakeSubmitter{results: []types.ActionResultV1{{Status: types.ActionResultRunning}, {Status: types.ActionResultSucceeded, MovedTo: "w2", MovedFrom: "w1"}}}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: time.Second}
	out := m.ExecuteMove(context.Background(), controller.LoadbalanceMove{JobID: "lb-1", Cycle: 1, TriggerResource: "CPU",
		Plan: types.MigrationPlan{PodName: "a", PodNamespace: "ml", SourceNode: "w1", TargetNode: "w2"}})
	if !out.Succeeded || !out.Moved || out.Status != string(types.ActionResultSucceeded) || out.TraceID != "ta" {
		t.Fatalf("outcome = %+v", out)
	}
	if len(sub.plans) != 1 {
		t.Fatalf("plans = %d", len(sub.plans))
	}
	p := sub.plans[0]
	if p.ActionType != types.ActionTypeMigration || p.DryRun || p.Target.Kind != "Pod" || p.Target.NodeName != "w2" ||
		p.TraceID != "ta" || p.ContextID != "ctx-ta" || p.ContextRevision != 2 {
		t.Fatalf("plan = %+v", p)
	}
	for k, want := range map[string]string{"source_node": "w1", "pvc": "data-a", "cause": "loadbalance", "trigger_resource": "CPU", "loadbalancing_id": "lb-1"} {
		if got, _ := p.Parameters[k].(string); got != want {
			t.Fatalf("param %s = %q, want %q", k, got, want)
		}
	}
	if err := validateMigrationPlan(p); err != nil {
		t.Fatalf("plan not accepted by the migration closed loop: %v", err)
	}
}

func TestLoadbalanceMoveCooldownIsNotASuccess(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a", "w1", traced("ta"), "data-a"))
	sub := &fakeSubmitter{results: []types.ActionResultV1{{Status: types.ActionResultCooldown, Evidence: []string{"anti-oscillation: moved 1m ago"}}}}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: time.Second}
	out := m.ExecuteMove(context.Background(), controller.LoadbalanceMove{JobID: "lb-1", Cycle: 1,
		Plan: types.MigrationPlan{PodName: "a", PodNamespace: "ml", SourceNode: "w1", TargetNode: "w2"}})
	if out.Succeeded || out.Moved || out.Status != string(types.ActionResultCooldown) || !strings.Contains(out.Reason, "anti-oscillation") {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestLoadbalanceMoveIneligiblePodIsSkippedWithoutSubmit(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a", "w1", nil, "data-a"))
	sub := &fakeSubmitter{}
	m := LoadbalanceMoves{Kube: kube, Actions: sub}
	out := m.ExecuteMove(context.Background(), controller.LoadbalanceMove{JobID: "lb-1", Cycle: 1,
		Plan: types.MigrationPlan{PodName: "a", PodNamespace: "ml", SourceNode: "w1", TargetNode: "w2"}})
	if out.Succeeded || out.Status != "skipped" || !strings.Contains(out.Reason, "trace") || len(sub.plans) != 0 {
		t.Fatalf("outcome = %+v plans=%d", out, len(sub.plans))
	}
}

func TestLoadbalanceMoveTimesOutWhenNeverTerminal(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a", "w1", traced("ta"), "data-a"))
	sub := &fakeSubmitter{results: []types.ActionResultV1{{Status: types.ActionResultRunning}}}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: 20 * time.Millisecond}
	out := m.ExecuteMove(context.Background(), controller.LoadbalanceMove{JobID: "lb-1", Cycle: 1,
		Plan: types.MigrationPlan{PodName: "a", PodNamespace: "ml", SourceNode: "w1", TargetNode: "w2"}})
	if out.Succeeded || !strings.Contains(out.Reason, "not finished") {
		t.Fatalf("outcome = %+v", out)
	}
}
