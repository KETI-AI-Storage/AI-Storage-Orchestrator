package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// ListByTrace는 같은 trace의 스냅샷만 수집 시각 순으로 돌려준다(단계 간 전송 계산용).
func TestConfigMapSnapshotRepositoryListByTrace(t *testing.T) {
	repo := NewConfigMapSnapshotRepository(fake.NewSimpleClientset(), "keti")
	ctx := context.Background()
	for i, s := range []types.StorageSnapshotV1{
		{SnapshotID: "b", Revision: 1, TraceID: "tr", CollectedAt: time.Unix(200, 0)},
		{SnapshotID: "a", Revision: 1, TraceID: "tr", CollectedAt: time.Unix(100, 0)},
		{SnapshotID: "c", Revision: 1, TraceID: "other", CollectedAt: time.Unix(150, 0)},
	} {
		s := s
		if err := repo.Put(ctx, &s); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	got, err := repo.ListByTrace(ctx, "tr")
	if err != nil || len(got) != 2 || got[0].SnapshotID != "a" || got[1].SnapshotID != "b" {
		t.Fatalf("list = %+v %v", got, err)
	}
}
