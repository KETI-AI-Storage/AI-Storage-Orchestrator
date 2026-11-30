package mountprobe

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"ai-storage-orchestrator/pkg/mountkey"
)

func node(name string, cp bool, ready bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if cp {
		n.Labels["node-role.kubernetes.io/control-plane"] = ""
		n.Spec.Taints = []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
	}
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}
	return n
}

// 주기 확인: control-plane·NotReady·cordon 노드는 건너뛰고, 키는 Bound RWX PVC 에서만 뽑아 중복을 없앤다.
func TestRunOnceSkipsControlPlaneAndRecords(t *testing.T) {
	objs := append(fieldLike(),
		node("mgmt-node", true, true),
		node("gpu-node2", false, true),
		node("gpu-node3", false, true),
		node("gpu-node-down", false, false),
	)
	cordoned := node("gpu-node-cordon", false, true)
	cordoned.Spec.Unschedulable = true
	objs = append(objs, cordoned)

	cs := fake.NewSimpleClientset(objs...)
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		p.Status.Phase = corev1.PodSucceeded
		return false, nil, nil
	})

	recorded := map[string][]mountkey.Observation{}
	r := NewRunner(cs, testCfg(), func(_ context.Context, n string, obs []mountkey.Observation) error {
		recorded[n] = obs
		return nil
	})
	r.now = func() time.Time { return time.Unix(1700, 0) }
	r.RunOnce(context.Background())

	if len(recorded) != 2 {
		t.Fatalf("목적지가 될 수 있는 노드 2개만 기대했으나 %d개: %v", len(recorded), keysOf(recorded))
	}
	for _, skip := range []string{"mgmt-node", "gpu-node-down", "gpu-node-cordon"} {
		if _, ok := recorded[skip]; ok {
			t.Fatalf("%s 를 확인했다(제외해야 한다)", skip)
		}
	}
	obs := recorded["gpu-node3"]
	if len(obs) != 1 {
		t.Fatalf("키 1개(두 RWX PVC 가 같은 프로비저너)만 기대했으나 %d개: %+v", len(obs), obs)
	}
	if obs[0].Result != "ok" || obs[0].Method != MethodProbePod || obs[0].MountKey != mountkey.Key("p", prov) {
		t.Fatalf("관측이 다르다: %+v", obs[0])
	}
	if obs[0].TsUnixMs != time.Unix(1700, 0).UnixMilli() {
		t.Fatalf("시각이 다르다: %+v", obs[0])
	}

	// 확인 파드는 남지 않는다.
	pods, _ := cs.CoreV1().Pods("ai-storage-workloads").List(context.Background(), metav1.ListOptions{})
	for _, p := range pods.Items {
		if p.Labels["app"] == "ai-storage-mount-probe" {
			t.Fatalf("확인 파드가 남았다: %s", p.Name)
		}
	}
}

// 쓸 수 있는 PVC 가 없으면 아무 노드도 확인하지 않는다(파드를 만들지 않는다).
func TestRunOnceWithoutRWXDoesNothing(t *testing.T) {
	cs := fake.NewSimpleClientset(node("gpu-node3", false, true))
	called := 0
	r := NewRunner(cs, testCfg(), func(context.Context, string, []mountkey.Observation) error { called++; return nil })
	r.RunOnce(context.Background())
	if called != 0 {
		t.Fatalf("기록을 %d번 했다", called)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" {
			t.Fatalf("확인 파드를 만들었다: %+v", a)
		}
	}
}

// 스위치를 끄면 주기 실행을 시작하지 않는다.
func TestRunnerDisabled(t *testing.T) {
	cfg := testCfg()
	cfg.Enabled = false
	cs := fake.NewSimpleClientset(fieldLike()...)
	called := 0
	r := NewRunner(cs, cfg, func(context.Context, string, []mountkey.Observation) error { called++; return nil })
	r.Start()
	r.Stop()
	if called != 0 {
		t.Fatalf("끈 상태에서 돌았다(%d)", called)
	}
}

func TestIsControlPlane(t *testing.T) {
	if !IsControlPlane(node("m", true, true)) {
		t.Fatal("라벨·taint 가 있는 노드를 control-plane 으로 보지 않았다")
	}
	if IsControlPlane(node("w", false, true)) {
		t.Fatal("워커를 control-plane 으로 보았다")
	}
}

func keysOf(m map[string][]mountkey.Observation) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
