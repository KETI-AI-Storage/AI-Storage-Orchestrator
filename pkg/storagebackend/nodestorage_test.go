package storagebackend

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// v2.13 bundle 3 item 8: 노드 로컬 스토리지 조회(QueryNodeStorage)는 어떤 어댑터에서도 값을 지어내지 않는다.
// stub = source=stub·quality=missing·사유 "Gluesys API 미수령", none = source=none·missing,
// mantafs/flexa = 연결 안 됨(ErrNotConnected) 사유.

func assertAllMissing(t *testing.T, ns NodeStorage) {
	t.Helper()
	if len(ns.Tiers) != 0 {
		t.Fatalf("non-measured adapter must report no tier values, got %+v", ns.Tiers)
	}
	if ns.StorageNodeID != "" || ns.RackID != "" {
		t.Fatalf("non-measured adapter must not fill ids: %+v", ns)
	}
	if ns.Quality.StorageNodeID != QualityMissing || ns.Quality.RackID != QualityMissing {
		t.Fatalf("quality must be missing, got %+v", ns.Quality)
	}
	if strings.TrimSpace(ns.Reason) == "" {
		t.Fatalf("missing data must carry a reason")
	}
	if ns.ObservedAt.IsZero() {
		t.Fatalf("observedAt (query time) must be set")
	}
	if ns.IsMeasured() {
		t.Fatalf("stub/none data must never be measured")
	}
}

func TestQueryNodeStorageStubIsMissing(t *testing.T) {
	a := newFixtureStub(t)
	ns, err := a.QueryNodeStorage(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("stub must answer (missing) without error: %v", err)
	}
	if ns.Source != SourceStub || ns.Node != "worker-1" {
		t.Fatalf("stub source/node: %+v", ns)
	}
	if !strings.Contains(ns.Reason, "Gluesys API 미수령") {
		t.Fatalf("stub reason must say the Gluesys API was not received: %q", ns.Reason)
	}
	assertAllMissing(t, ns)
}

func TestQueryNodeStorageNoneIsMissing(t *testing.T) {
	ns, err := NewNone().QueryNodeStorage(context.Background(), "worker-1")
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("none must return ErrNotConnected, got %v", err)
	}
	if ns.Source != SourceNone || ns.Node != "worker-1" {
		t.Fatalf("none source/node: %+v", ns)
	}
	assertAllMissing(t, ns)
}

func TestQueryNodeStorageNotConnectedAdapters(t *testing.T) {
	for _, a := range []Adapter{NewMantaFS("10.0.0.1:9000"), NewFlexA()} {
		ns, err := a.QueryNodeStorage(context.Background(), "n1")
		if !errors.Is(err, ErrNotConnected) {
			t.Fatalf("%s: want ErrNotConnected, got %v", a.Name(), err)
		}
		if !strings.Contains(ns.Reason, "not implemented") {
			t.Fatalf("%s: reason must say the node query is not implemented: %q", a.Name(), ns.Reason)
		}
		assertAllMissing(t, ns)
	}
}

// IsMeasured는 source=backend 이고 해당 품질이 measured 일 때만 true 다.
func TestNodeStorageMeasuredRule(t *testing.T) {
	ns := NodeStorage{Source: SourceStub, Tiers: []TierStorage{{Tier: "NVME", Quality: TierQuality{FreeBytes: QualityMeasured}}}}
	if ns.IsMeasured() {
		t.Fatalf("stub source with measured quality label is still not measured")
	}
	ns.Source = SourceBackend
	if !ns.IsMeasured() {
		t.Fatalf("backend source with a measured field must be measured")
	}
	ns.Tiers[0].Quality.FreeBytes = QualityEstimated
	if ns.IsMeasured() {
		t.Fatalf("estimated is not measured")
	}
}
