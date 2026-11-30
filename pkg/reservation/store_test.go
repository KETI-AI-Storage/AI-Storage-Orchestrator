package reservation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestConfigMapStoreRoundTripAndLabels(t *testing.T) {
	client := fake.NewSimpleClientset()
	store := NewConfigMapStore(client, "kube-system")
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	r := &Reservation{ID: "rsv-1", Namespace: "ws", WorkloadKey: "ws/tr-a", TraceID: "tr-a", Node: "w2", State: StatePrepared,
		Resources: Resources{CPUMilli: 500, MemoryBytes: 1 << 30}, CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	if err := store.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	cm, err := client.CoreV1().ConfigMaps("kube-system").Get(context.Background(), ConfigMapName("rsv-1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Labels[ConfigMapLabel] != "true" || cm.Labels[StateLabel] != "prepared" || cm.Labels[NodeLabel] != "w2" {
		t.Fatalf("labels=%v", cm.Labels)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(cm.Data[DataKey]), &decoded); err != nil || decoded["api_version"] != APIVersion || decoded["state"] != "prepared" {
		t.Fatalf("payload=%s err=%v", cm.Data[DataKey], err)
	}
	r.State = StateCommitted
	if err := store.Update(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(context.Background(), "rsv-1")
	if err != nil || got.State != StateCommitted || got.Resources.CPUMilli != 500 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	cm, _ = client.CoreV1().ConfigMaps("kube-system").Get(context.Background(), ConfigMapName("rsv-1"), metav1.GetOptions{})
	if cm.Labels[StateLabel] != "committed" {
		t.Fatalf("state label not updated: %v", cm.Labels)
	}
	list, err := store.List(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("list=%v err=%v", list, err)
	}
	if err := store.Delete(context.Background(), "rsv-1"); err != nil {
		t.Fatal(err)
	}
	if list, _ := store.List(context.Background()); len(list) != 0 {
		t.Fatalf("delete did not remove the record")
	}
}

func TestConfigMapStoreIgnoresUnlabelledConfigMaps(t *testing.T) {
	client := fake.NewSimpleClientset()
	store := NewConfigMapStore(client, "kube-system")
	if list, err := store.List(context.Background()); err != nil || len(list) != 0 {
		t.Fatalf("list=%v err=%v", list, err)
	}
}
