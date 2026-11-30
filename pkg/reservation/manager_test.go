package reservation

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func testNode(name, cpu, mem string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func testPod(ns, name, node, cpu, mem string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestManager(t *testing.T, objs ...interface{}) (*Manager, *clock, *MemoryStore) {
	t.Helper()
	client := fake.NewSimpleClientset()
	for _, o := range objs {
		switch v := o.(type) {
		case *corev1.Node:
			if _, err := client.CoreV1().Nodes().Create(context.Background(), v, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *corev1.Pod:
			if _, err := client.CoreV1().Pods(v.Namespace).Create(context.Background(), v, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	c := &clock{t: time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)}
	store := NewMemoryStore()
	return &Manager{Store: store, Client: client, TTL: 10 * time.Minute, Now: c.now}, c, store
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func req(trace, node string, cpuMilli, memBytes int64) PrepareRequest {
	return PrepareRequest{TraceID: trace, Namespace: "ws", Workload: "train-" + trace, MigrationID: "migration-" + trace,
		PlannedNode: node, SourceNode: "src", Resources: Resources{CPUMilli: cpuMilli, MemoryBytes: memBytes}}
}

func TestPrepareReservesPlannedNodeWhenItFits(t *testing.T) {
	buf := captureLog(t)
	m, c, _ := newTestManager(t, testNode("w2", "4", "8Gi", nil), testPod("ws", "busy", "w2", "1", "1Gi", nil))
	r, err := m.Prepare(context.Background(), req("tr-a", "w2", 2000, 1<<30))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if r.Node != "w2" || r.State != StatePrepared || r.ID == "" {
		t.Fatalf("unexpected reservation %+v", r)
	}
	if !r.ExpiresAt.Equal(c.t.Add(10 * time.Minute)) {
		t.Fatalf("expires_at=%s want created+TTL", r.ExpiresAt)
	}
	if r.WorkloadKey != "ws/tr-a" {
		t.Fatalf("workload key=%q want namespace/trace", r.WorkloadKey)
	}
	out := buf.String()
	if !strings.Contains(out, "trace_id=tr-a [2PC] prepare id="+r.ID+" node=w2") || !strings.Contains(out, "placement=same-node") {
		t.Fatalf("missing [2PC] prepare line: %s", out)
	}
}

func TestPrepareSubtractsOtherWorkloadsReservationsAndFallsBackToSameRack(t *testing.T) {
	buf := captureLog(t)
	rack := map[string]string{DefaultRackLabel: "rack-1"}
	m, _, _ := newTestManager(t,
		testNode("w2", "4", "8Gi", rack), testNode("w3", "4", "8Gi", rack), testNode("w4", "16", "64Gi", map[string]string{DefaultRackLabel: "rack-2"}))
	// 다른 워크로드가 w2의 3코어를 예약 → 2코어 요청은 w2에 안 맞고 같은 랙 w3로 간다(다른 랙 w4는 후보 아님).
	if _, err := m.Prepare(context.Background(), req("tr-other", "w2", 3000, 1<<30)); err != nil {
		t.Fatal(err)
	}
	r, err := m.Prepare(context.Background(), req("tr-b", "w2", 2000, 1<<30))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if r.Node != "w3" || r.Placement != PlacementSameRack {
		t.Fatalf("want same-rack fallback to w3, got %+v", r)
	}
	out := buf.String()
	if !strings.Contains(out, "trace_id=tr-b [2PC] prepare candidates order=w2(same-node),w3(same-rack "+DefaultRackLabel+"=rack-1)") {
		t.Fatalf("missing fallback order line: %s", out)
	}
	if !strings.Contains(out, "w2: cpu need 2000m free 1000m") {
		t.Fatalf("missing planned-node rejection reason: %s", out)
	}
}

func TestPrepareDoesNotPenaliseSameWorkloadReservation(t *testing.T) {
	m, _, _ := newTestManager(t, testNode("w2", "4", "8Gi", nil))
	first, err := m.Prepare(context.Background(), req("tr-a", "w2", 3000, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	again := req("tr-a", "w2", 3000, 1<<30)
	again.MigrationID = "migration-retry"
	second, err := m.Prepare(context.Background(), again)
	if err != nil {
		t.Fatalf("same workload must not be blocked by its own reservation: %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("different migration must get its own reservation")
	}
}

func TestPrepareIsIdempotentPerMigration(t *testing.T) {
	m, _, store := newTestManager(t, testNode("w2", "4", "8Gi", nil))
	first, _ := m.Prepare(context.Background(), req("tr-a", "w2", 1000, 1<<30))
	second, err := m.Prepare(context.Background(), req("tr-a", "w2", 1000, 1<<30))
	if err != nil || second.ID != first.ID {
		t.Fatalf("want same reservation for the same migration, got %v %v", second, err)
	}
	all, _ := store.List(context.Background())
	if len(all) != 1 {
		t.Fatalf("want 1 record, got %d", len(all))
	}
}

func TestPrepareRefusesWhenNoNodeFitsAndNoRackLabel(t *testing.T) {
	buf := captureLog(t)
	m, _, store := newTestManager(t, testNode("w2", "1", "8Gi", nil), testNode("w3", "64", "64Gi", nil))
	_, err := m.Prepare(context.Background(), req("tr-c", "w2", 2000, 1<<30))
	if err == nil || !strings.Contains(err.Error(), "no node can hold the reservation") {
		t.Fatalf("want refusal, got %v", err)
	}
	all, _ := store.List(context.Background())
	if len(all) != 0 {
		t.Fatalf("refused prepare must not leave a record")
	}
	if !strings.Contains(buf.String(), "no same-rack fallback: planned node w2 has no "+DefaultRackLabel+" label") {
		t.Fatalf("missing no-rack reason: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "trace_id=tr-c [2PC] prepare refused") {
		t.Fatalf("missing refused line: %s", buf.String())
	}
}

func TestPrepareOwnerPodAlreadyOnNodeIsNotCountedTwice(t *testing.T) {
	m, _, _ := newTestManager(t, testNode("w2", "4", "8Gi", nil))
	r, err := m.Prepare(context.Background(), req("tr-a", "w2", 3000, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	// 예약 주인 파드가 w2에 올라오면 그 파드 요청이 이미 세어지므로 예약은 더 빼지 않는다.
	owner := testPod("ws", "moved", "w2", "3", "1Gi", map[string]string{PodLabel: r.ID})
	if _, err := m.Client.CoreV1().Pods("ws").Create(context.Background(), owner, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	free, _, err := m.Free(context.Background(), "w2", "ws/tr-other", m.now())
	if err != nil {
		t.Fatal(err)
	}
	if free.CPUMilli != 1000 {
		t.Fatalf("free cpu=%d want 1000 (4000 - owner pod 3000, reservation not double counted)", free.CPUMilli)
	}
}

func TestCommitReleaseAndExpire(t *testing.T) {
	buf := captureLog(t)
	m, c, store := newTestManager(t, testNode("w2", "4", "8Gi", nil))
	r, _ := m.Prepare(context.Background(), req("tr-a", "w2", 1000, 1<<30))
	committed, err := m.Commit(context.Background(), r.ID, "moved Job admitted, pod Running on w2")
	if err != nil || committed.State != StateCommitted {
		t.Fatalf("commit: %v %+v", err, committed)
	}
	released, err := m.Release(context.Background(), r.ID, "move complete")
	if err != nil || released.State != StateReleased {
		t.Fatalf("release: %v %+v", err, released)
	}
	if _, err := m.Release(context.Background(), r.ID, "again"); err != nil {
		t.Fatalf("release of a released reservation must be a no-op: %v", err)
	}
	if _, err := m.Commit(context.Background(), r.ID, "late"); err == nil {
		t.Fatalf("commit after release must fail")
	}
	// TTL 만료: 다른 예약은 GC가 expired로 바꾸고, 그 전에도 활성으로 세지 않는다.
	r2, _ := m.Prepare(context.Background(), req("tr-x", "w2", 1000, 1<<30))
	c.t = c.t.Add(11 * time.Minute)
	if got, _ := store.Get(context.Background(), r2.ID); got.Active(c.t) {
		t.Fatalf("reservation past expires_at must not be active")
	}
	if _, err := m.Commit(context.Background(), r2.ID, "late"); err == nil {
		t.Fatalf("commit of an expired reservation must fail")
	}
	expired, _, err := m.GC(context.Background())
	if err != nil || expired != 1 {
		t.Fatalf("gc expired=%d err=%v", expired, err)
	}
	got, _ := store.Get(context.Background(), r2.ID)
	if got.State != StateExpired {
		t.Fatalf("state=%s want expired", got.State)
	}
	// 보존기간이 지나면 종료 기록 삭제
	c.t = c.t.Add(2 * time.Hour)
	_, deleted, _ := m.GC(context.Background())
	if deleted != 2 {
		t.Fatalf("deleted=%d want 2", deleted)
	}
	out := buf.String()
	for _, want := range []string{"trace_id=tr-a [2PC] commit id=" + r.ID, "trace_id=tr-a [2PC] release id=" + r.ID, "trace_id=tr-x [2PC] expire id=" + r2.ID} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
}

func TestTTLHintExtendsExpiry(t *testing.T) {
	m, c, _ := newTestManager(t, testNode("w2", "4", "8Gi", nil))
	rq := req("tr-a", "w2", 1000, 1<<30)
	rq.TTL = 30 * time.Minute
	r, _ := m.Prepare(context.Background(), rq)
	if !r.ExpiresAt.Equal(c.t.Add(30 * time.Minute)) {
		t.Fatalf("expires_at=%s want +30m (longer request TTL)", r.ExpiresAt)
	}
}

func TestResourcesFromContainers(t *testing.T) {
	spec := &corev1.PodSpec{
		Containers: []corev1.Container{
			{Name: "a", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}}},
			{Name: "gpu", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{GPUResource: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi")}}},
			{Name: "done", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}}},
		},
	}
	got := ResourcesFromPodSpec(spec, func(name string) bool { return name != "done" })
	if got.CPUMilli != 500 || got.MemoryBytes != 2<<30 || got.GPU != 1 {
		t.Fatalf("resources=%+v (completed container must be excluded, limits used when requests are absent)", got)
	}
}
