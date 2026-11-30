package reservation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// stageCM은 스케줄러(stagecontinuity.go)가 쓰는 단계 Soft-Reserve 기록과 같은 모양의 ConfigMap을 만든다.
// 오케스트레이터 구조체에 없는 필드(workflow_uid, stage_id, next_stages, rack, rack_label)를 포함한다.
func stageCM(t *testing.T, ns, id, node, state string, cpuMilli int64, created, expires, updated time.Time, extra map[string]interface{}) *corev1.ConfigMap {
	t.Helper()
	payload := map[string]interface{}{
		"api_version": APIVersion, "id": id, "namespace": "ws", "workload": "wf-1", "workload_key": "ws/wf-1",
		"trace_id": "tr-stage", "node": node, "planned_node": node, "placement": PlacementSameNode,
		"resources": map[string]interface{}{"cpu_milli": cpuMilli, "memory_bytes": 1 << 30, "gpu": 0},
		"state":     state, "created_at": created, "expires_at": expires, "updated_at": updated,
		"reason":  "next stage hold",
		"history": []map[string]interface{}{{"state": "prepared", "at": created, "reason": "next stage hold"}},
	}
	for k, v := range extra {
		payload[k] = v
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: ConfigMapName(id), Namespace: ns, Labels: map[string]string{
			ConfigMapLabel: "true", StateLabel: state, NodeLabel: node}},
		Data: map[string]string{DataKey: string(b)},
	}
}

func stageExtra() map[string]interface{} {
	return map[string]interface{}{
		"workflow_uid": "wf-uid-1", "stage_id": "preprocess", "next_stages": []string{"train"},
		"rack": "rack-1", "rack_label": DefaultRackLabel,
	}
}

// 스케줄러 소유 기록(rsv-stage-*, 또는 workflow_uid 보유)은 오케스트레이터 GC가 만료·삭제하지 않는다.
// 오케스트레이터 자기 기록은 종전대로 만료·삭제된다.
func TestGCSkipsSchedulerStageRecordsButHandlesOwn(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(testNode("w2", "8", "16Gi", nil))
	store := NewConfigMapStore(client, "kube-system")
	c := &clock{t: time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)}
	m := &Manager{Store: store, Client: client, TTL: 10 * time.Minute, Now: c.now}

	past := c.t.Add(-3 * time.Hour)
	// ① TTL 지난 단계 예약(prepared) ② 보존기간 지난 종료 단계 예약 ③ id 접두사는 아니지만 workflow_uid 보유
	foreign := []*corev1.ConfigMap{
		stageCM(t, "kube-system", "rsv-stage-aaaa1111", "w2", "prepared", 1000, past, past.Add(10*time.Minute), past, stageExtra()),
		stageCM(t, "kube-system", "rsv-stage-bbbb2222", "w2", "released", 1000, past, past.Add(10*time.Minute), past, stageExtra()),
		stageCM(t, "kube-system", "rsv-cccc3333", "w2", "prepared", 1000, past, past.Add(10*time.Minute), past, map[string]interface{}{"workflow_uid": "wf-uid-2"}),
	}
	before := map[string]string{}
	for _, cm := range foreign {
		if _, err := client.CoreV1().ConfigMaps("kube-system").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		before[cm.Name] = cm.Data[DataKey]
	}
	// 오케스트레이터 자기 기록: 하나는 만료 대상, 하나는 삭제 대상
	ownExpire, err := m.Prepare(ctx, req("tr-own", "w2", 500, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	ownDelete, err := m.Prepare(ctx, req("tr-del", "w2", 500, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Release(ctx, ownDelete.ID, "done"); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(2 * time.Hour) // 자기 기록 둘 다 TTL·보존기간 경과

	expired, deleted, err := m.GC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if expired != 1 || deleted != 1 {
		t.Fatalf("expired=%d deleted=%d, want 1/1 (own records only)", expired, deleted)
	}
	for name, payload := range before {
		cm, err := client.CoreV1().ConfigMaps("kube-system").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("scheduler-owned %s must not be deleted: %v", name, err)
		}
		if cm.Data[DataKey] != payload {
			t.Fatalf("scheduler-owned %s rewritten:\nbefore=%s\nafter=%s", name, payload, cm.Data[DataKey])
		}
	}
	if got, err := store.Get(ctx, ownExpire.ID); err != nil || got.State != StateExpired {
		t.Fatalf("own record not expired: %+v err=%v", got, err)
	}
	if _, err := store.Get(ctx, ownDelete.ID); err != ErrNotFound {
		t.Fatalf("own terminal record not deleted: err=%v", err)
	}
}

// 단계 예약은 GC 소유가 아니어도 빈 용량 계산에서는 다른 워크로드 예약으로 계속 센다.
func TestFreeStillCountsSchedulerStageReservations(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(testNode("w2", "4", "8Gi", nil))
	store := NewConfigMapStore(client, "kube-system")
	c := &clock{t: time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)}
	m := &Manager{Store: store, Client: client, TTL: 10 * time.Minute, Now: c.now}
	cm := stageCM(t, "kube-system", "rsv-stage-dddd4444", "w2", "prepared", 3000, c.t, c.t.Add(10*time.Minute), c.t, stageExtra())
	if _, err := client.CoreV1().ConfigMaps("kube-system").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	free, _, err := m.Free(ctx, "w2", "ws/tr-b", c.t)
	if err != nil {
		t.Fatal(err)
	}
	if free.CPUMilli != 1000 {
		t.Fatalf("free cpu=%dm, want 1000m (4000 - stage hold 3000)", free.CPUMilli)
	}
	if _, err := m.Prepare(ctx, req("tr-b", "w2", 2000, 1<<30)); err == nil {
		t.Fatalf("prepare must be refused: stage reservation holds 3 of 4 cores")
	}
}

// 기록을 다시 쓰는 경로(Get→Update)는 모르는 JSON 필드를 보존해야 한다.
func TestConfigMapStoreUpdatePreservesUnknownFields(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	store := NewConfigMapStore(client, "kube-system")
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cm := stageCM(t, "kube-system", "rsv-eeee5555", "w2", "prepared", 1000, now, now.Add(10*time.Minute), now, stageExtra())
	if _, err := client.CoreV1().ConfigMaps("kube-system").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r, err := store.Get(ctx, "rsv-eeee5555")
	if err != nil {
		t.Fatal(err)
	}
	r.State = StateCommitted
	if err := store.Update(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, _ := client.CoreV1().ConfigMaps("kube-system").Get(ctx, ConfigMapName("rsv-eeee5555"), metav1.GetOptions{})
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(got.Data[DataKey]), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["state"] != "committed" {
		t.Fatalf("known field not updated: %v", payload["state"])
	}
	for k, want := range map[string]string{"workflow_uid": "wf-uid-1", "stage_id": "preprocess", "rack": "rack-1", "rack_label": DefaultRackLabel} {
		if payload[k] != want {
			t.Fatalf("unknown field %s=%v, want %s (payload=%s)", k, payload[k], want, got.Data[DataKey])
		}
	}
	if ns, ok := payload["next_stages"].([]interface{}); !ok || len(ns) != 1 || ns[0] != "train" {
		t.Fatalf("next_stages lost: %v", payload["next_stages"])
	}
	// 메모리 저장소의 복제본도 모르는 필드를 공유하지 않고 복사해야 한다.
	ms := NewMemoryStore()
	if err := ms.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.Unknown["stage_id"] = json.RawMessage(`"mutated"`)
	back, _ := ms.Get(ctx, r.ID)
	if string(back.Unknown["stage_id"]) != `"preprocess"` {
		t.Fatalf("memory store clone shares Unknown map: %s", back.Unknown["stage_id"])
	}
}
