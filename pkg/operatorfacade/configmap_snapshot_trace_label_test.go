package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// v2.13: trace 조회가 스냅샷 ConfigMap 전체(4.82: ~1,000개)를 LIST·디코드하지 않는다 — Put이 trace 라벨을 달고
// 조회는 그 라벨로만 LIST한다. 라벨 없는 옛 ConfigMap은 BackfillTraceLabels가 한 번 라벨을 단다(그 전에는
// 라벨 없는 것만 추가로 훑는다).

func listSelectors(c *fake.Clientset) *[]string {
	var sel []string
	c.PrependReactor("list", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sel = append(sel, a.(k8stesting.ListAction).GetListRestrictions().Labels.String())
		return false, nil, nil
	})
	return &sel
}

func legacySnapshotCM(name, trace string, at int64) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "keti", Labels: map[string]string{snapshotConfigMapLabel: "true"}},
		Data: map[string]string{snapshotConfigMapDataKey: `{"snapshot_id":"` + name + `","revision":1,"trace_id":"` + trace + `","collected_at":"` +
			time.Unix(at, 0).UTC().Format(time.RFC3339) + `"}`}}
}

func TestSnapshotPutLabelsTraceAndLookupUsesIt(t *testing.T) {
	c := fake.NewSimpleClientset(legacySnapshotCM("keti-snapshot-legacy1", "tr-x", 50), legacySnapshotCM("keti-snapshot-legacy2", "other", 60))
	repo := NewConfigMapSnapshotRepository(c, "keti")
	ctx := context.Background()
	for _, s := range []types.StorageSnapshotV1{
		{SnapshotID: "b", Revision: 1, TraceID: "tr-x", CollectedAt: time.Unix(200, 0)},
		{SnapshotID: "a", Revision: 1, TraceID: "tr-x", CollectedAt: time.Unix(100, 0)},
		{SnapshotID: "c", Revision: 1, TraceID: "other", CollectedAt: time.Unix(150, 0)},
	} {
		s := s
		if err := repo.Put(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	cms, _ := c.CoreV1().ConfigMaps("keti").List(ctx, metav1.ListOptions{LabelSelector: snapshotTraceLabel + "=tr-x"})
	if len(cms.Items) != 2 {
		t.Fatalf("Put must label the trace: %d labelled", len(cms.Items))
	}
	sel := listSelectors(c)
	got, err := repo.ListByTrace(ctx, "tr-x")
	if err != nil || len(got) != 3 || got[0].SnapshotID != "keti-snapshot-legacy1" || got[1].SnapshotID != "a" || got[2].SnapshotID != "b" {
		t.Fatalf("list (labelled + legacy, by time) = %+v %v", got, err)
	}
	latest, err := repo.GetLatestByTrace(ctx, "tr-x")
	if err != nil || latest == nil || latest.SnapshotID != "b" {
		t.Fatalf("latest = %+v %v", latest, err)
	}
	for _, s := range *sel {
		if !strings.Contains(s, snapshotTraceLabel) {
			t.Fatalf("every lookup LIST must filter on the trace label (or its absence), got selector %q", s)
		}
	}
}

func TestSnapshotBackfillLabelsLegacyOnce(t *testing.T) {
	c := fake.NewSimpleClientset(legacySnapshotCM("keti-snapshot-legacy1", "tr-x", 50), legacySnapshotCM("keti-snapshot-legacy2", "other", 60),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "keti-snapshot-bad", Namespace: "keti", Labels: map[string]string{snapshotConfigMapLabel: "true"}},
			Data: map[string]string{snapshotConfigMapDataKey: "not json"}})
	repo := NewConfigMapSnapshotRepository(c, "keti")
	ctx := context.Background()
	n, err := repo.BackfillTraceLabels(ctx)
	if err != nil || n != 2 {
		t.Fatalf("backfill labelled %d (want 2; undecodable left alone): %v", n, err)
	}
	cm, _ := c.CoreV1().ConfigMaps("keti").Get(ctx, "keti-snapshot-legacy2", metav1.GetOptions{})
	if cm.Labels[snapshotTraceLabel] != "other" {
		t.Fatalf("labels %v", cm.Labels)
	}
	if n, _ := repo.BackfillTraceLabels(ctx); n != 0 {
		t.Fatalf("second backfill must find nothing to do, labelled %d", n)
	}
	got, _ := repo.ListByTrace(ctx, "tr-x")
	if len(got) != 1 || got[0].SnapshotID != "keti-snapshot-legacy1" {
		t.Fatalf("after backfill: %+v", got)
	}
}

func TestSnapshotTraceLabelValueIsLabelSafe(t *testing.T) {
	if v := snapshotTraceLabelValue("tr-7b3439d312bfbf70"); v != "tr-7b3439d312bfbf70" {
		t.Fatalf("label-safe trace kept as is, got %q", v)
	}
	long := strings.Repeat("x", 70)
	for _, tr := range []string{"a/b", long, "-lead", "has space"} {
		v := snapshotTraceLabelValue(tr)
		if !strings.HasPrefix(v, "h-") || len(v) > 63 || v != snapshotTraceLabelValue(tr) {
			t.Fatalf("%q -> %q: want deterministic hashed label value", tr, v)
		}
	}
	repo := NewConfigMapSnapshotRepository(fake.NewSimpleClientset(), "keti")
	s := types.StorageSnapshotV1{SnapshotID: "z", Revision: 1, TraceID: "a/b", CollectedAt: time.Unix(1, 0)}
	if err := repo.Put(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.ListByTrace(context.Background(), "a/b"); len(got) != 1 {
		t.Fatalf("hashed trace round trip: %+v", got)
	}
}
