package tier

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

func TestConfigMapHistoryRecordAndList(t *testing.T) {
	h := &ConfigMapHistory{Client: fake.NewSimpleClientset(), Namespace: "keti"}
	ctx := context.Background()
	for i, pvc := range []string{"b", "a", "a"} {
		if err := h.Record(ctx, MoveRecord{MigrationID: "m" + string(rune('0'+i)), Namespace: ns, PVC: pvc, StartedAt: time.Unix(int64(100-i), 0), Status: StatusDryRun}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := h.List(ctx, "", "")
	a, _ := h.List(ctx, ns, "a")
	if len(all) != 3 || len(a) != 2 || !a[0].StartedAt.Before(a[1].StartedAt) {
		t.Fatalf("all=%d a=%+v", len(all), a)
	}
}

func TestResolverAdapterAddsSyntheticNote(t *testing.T) {
	ad := ResolverAdapter{Reader: &Synthetic{Client: cluster(), Mapping: mapping(t)}}
	tier, pool, src, reason, err := ad.ResolvePVC(context.Background(), ns, "t-l2")
	if err != nil || tier != "Tier1" || pool != "nvmepool" || src != "synthetic(storageclass-param)" || !strings.Contains(reason, "모의 풀") {
		t.Fatalf("%s %s %s %q %v", tier, pool, src, reason, err)
	}
	// 환경 특정 문구(예: 4.80 sda)는 코드가 아니라 env(TIER_SYNTHETIC_NOTE)로 주입한다.
	if strings.Contains(reason, "4.80") || strings.Contains(reason, "sda") {
		t.Fatalf("default note must not assert a specific environment: %q", reason)
	}
	t.Setenv(EnvSyntheticNote, "4.80 note")
	if _, _, _, reason, _ = ad.ResolvePVC(context.Background(), ns, "t-l2"); !strings.Contains(reason, "4.80 note") {
		t.Fatalf("env note not applied: %q", reason)
	}
}
