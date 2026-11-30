package operatorfacade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"
)

type fakeTraceSnapshots struct {
	snaps []*types.StorageSnapshotV1
	err   error
	asked string
}

func (f *fakeTraceSnapshots) ListByTrace(_ context.Context, trace string) ([]*types.StorageSnapshotV1, error) {
	f.asked = trace
	return f.snaps, f.err
}

// waitSnap 은 collected_at = acted + offset, 60초 구간, storage_wait_ratio = v 인 스냅샷이다.
func waitSnap(pod string, acted time.Time, offset time.Duration, v float64) *types.StorageSnapshotV1 {
	s := &types.StorageSnapshotV1{Pod: pod, TraceID: "tr-1", CollectedAt: acted.Add(offset), WindowSeconds: 60}
	s.Metrics.StorageWaitRatio = types.MetricSample{Value: &v, Availability: "available", Source: "io.pressure"}
	return s
}

// before 3개(동작 전 360초 안), after 3개(구간이 동작 뒤에 시작). 각각 값 b, a.
func waitSeries(pod string, acted time.Time, b, a []float64) []*types.StorageSnapshotV1 {
	var out []*types.StorageSnapshotV1
	for i, v := range b {
		out = append(out, waitSnap(pod, acted, -time.Duration(60*(len(b)-i))*time.Second, v))
	}
	for i, v := range a {
		out = append(out, waitSnap(pod, acted, time.Duration(60*(i+2))*time.Second, v))
	}
	return out
}

func storageJudge(f *fakeTraceSnapshots, now time.Time) (WorkloadStorageEffect, *time.Duration) {
	slept := new(time.Duration)
	return WorkloadStorageEffect{Snapshots: f, Report: DefaultReportRule(), Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) { *slept += d }}, slept
}

func TestWorkloadStorageEffectUsesTheReportRule(t *testing.T) {
	acted := time.Unix(1_000_000, 0)
	cases := []struct {
		name   string
		b, a   []float64
		effect string
	}{
		{"improved", []float64{0.40, 0.41, 0.39}, []float64{0.20, 0.21, 0.19}, types.EffectImproved},
		{"no effect", []float64{0.40, 0.41, 0.39}, []float64{0.40, 0.42, 0.39}, types.EffectNoEffect},
		{"degraded", []float64{0.20, 0.21, 0.19}, []float64{0.40, 0.41, 0.39}, types.EffectDegraded},
	}
	for _, c := range cases {
		f := &fakeTraceSnapshots{snaps: waitSeries("wl/trainer-0", acted, c.b, c.a)}
		j, slept := storageJudge(f, acted)
		got := j.JudgeWorkloadStorage(context.Background(), controller.WorkloadStorageEffectInput{Operator: "caching", TraceID: "tr-1", Pod: "wl/trainer-0", ActedAt: acted})
		if got.Effect != c.effect || got.Basis != WorkloadStorageEffectBasis || got.Report == nil || got.Report.Basis != WorkloadStorageEffectBasis {
			t.Fatalf("%s: %+v (report %+v)", c.name, got, got.Report)
		}
		if got.Report.SamplesBefore != 3 || got.Report.SamplesAfter != 3 || got.Report.ImprovementMin != 0.10 || got.Report.DegradeMin != 0.10 {
			t.Fatalf("%s: report %+v", c.name, got.Report)
		}
		// after 구간 끝(재측정 300초 + 표본 4×15초)까지 기다린다
		if *slept != 360*time.Second || f.asked != "tr-1" {
			t.Fatalf("%s: slept %s asked %q", c.name, *slept, f.asked)
		}
	}
}

func TestWorkloadStorageEffectFiltersPodsAndWindows(t *testing.T) {
	acted := time.Unix(1_000_000, 0)
	snaps := waitSeries("wl/trainer-0", acted, []float64{0.2, 0.2, 0.2}, []float64{0.2, 0.2, 0.2})
	// 다른 파드·복사 파드·동작을 걸친 구간·오래된 표본·stale·unavailable 은 빠져야 한다(넣으면 DEGRADED 가 된다)
	snaps = append(snaps,
		waitSnap("wl/other", acted, 120*time.Second, 0.9),
		waitSnap("wl/cache-copy-x", acted, 120*time.Second, 0.9),
		waitSnap("wl/trainer-0", acted, 30*time.Second, 0.9),   // 구간 시작 = acted-30s (동작을 걸침)
		waitSnap("wl/trainer-0", acted, -400*time.Second, 0.9), // before 범위(360초) 밖
		waitSnap("wl/trainer-0", acted, 420*time.Second, 0.9),  // after 범위 밖
	)
	st := waitSnap("wl/trainer-0", acted, 180*time.Second, 0.9)
	st.Metrics.StorageWaitRatio.Stale = true
	un := waitSnap("wl/trainer-0", acted, 240*time.Second, 0.9)
	un.Metrics.StorageWaitRatio = types.MetricSample{Availability: "unavailable", Reason: "no io.pressure"}
	snaps = append(snaps, st, un)
	f := &fakeTraceSnapshots{snaps: snaps}
	j, _ := storageJudge(f, acted)
	got := j.JudgeWorkloadStorage(context.Background(), controller.WorkloadStorageEffectInput{TraceID: "tr-1", Pod: "wl/trainer-0", ActedAt: acted})
	if got.Effect == types.EffectDegraded || got.Report.SamplesBefore != 3 || got.Report.SamplesAfter != 3 {
		t.Fatalf("filtered samples only: %+v report %+v", got, got.Report)
	}
	if !strings.Contains(got.Reason, "skipped 2") {
		t.Fatalf("unusable samples must be counted in the reason: %q", got.Reason)
	}
	// 파드 지정 없음 = trace 전체, 단 ExcludePods 는 뺀다
	j, _ = storageJudge(&fakeTraceSnapshots{snaps: append(waitSeries("wl/a", acted, []float64{0.2, 0.2, 0.2}, []float64{0.2, 0.2, 0.2}),
		waitSnap("wl/cache-copy-x", acted, 120*time.Second, 0.9))}, acted)
	got = j.JudgeWorkloadStorage(context.Background(), controller.WorkloadStorageEffectInput{TraceID: "tr-1", ExcludePods: []string{"wl/cache-copy-x"}, ActedAt: acted})
	if got.Effect == types.EffectDegraded || got.Report.SamplesAfter != 3 {
		t.Fatalf("excluded pod must not count: %+v", got.Report)
	}
}

// 측정할 수 없으면 UNKNOWN(미측정) — DEGRADED 가 아니다.
func TestWorkloadStorageEffectMissingDataIsUnmeasured(t *testing.T) {
	acted := time.Unix(1_000_000, 0)
	in := controller.WorkloadStorageEffectInput{TraceID: "tr-1", Pod: "wl/trainer-0", ActedAt: acted}
	check := func(name string, got controller.WorkloadStorageEffect, want string) {
		t.Helper()
		if got.Effect != types.EffectUnknown || !strings.Contains(got.Reason, want) {
			t.Fatalf("%s: %+v", name, got)
		}
		if got.Report != nil && got.Report.Outcome != "unmeasured" {
			t.Fatalf("%s: report outcome %q", name, got.Report.Outcome)
		}
	}
	j, _ := storageJudge(&fakeTraceSnapshots{}, acted)
	check("no snapshots", j.JudgeWorkloadStorage(context.Background(), in), "not measured")
	j, _ = storageJudge(&fakeTraceSnapshots{snaps: waitSeries("wl/trainer-0", acted, nil, []float64{0.9, 0.9, 0.9})}, acted)
	check("no before", j.JudgeWorkloadStorage(context.Background(), in), "before 0")
	j, _ = storageJudge(&fakeTraceSnapshots{err: errors.New("forbidden")}, acted)
	check("list error", j.JudgeWorkloadStorage(context.Background(), in), "forbidden")
	j, _ = storageJudge(nil, acted)
	j.Snapshots = nil
	check("no store", j.JudgeWorkloadStorage(context.Background(), in), "not configured")
	j, _ = storageJudge(&fakeTraceSnapshots{}, acted)
	check("no trace", j.JudgeWorkloadStorage(context.Background(), controller.WorkloadStorageEffectInput{TraceID: "-", ActedAt: acted}), "no trace id")
	j, _ = storageJudge(&fakeTraceSnapshots{}, acted)
	j.Report = nil
	check("legacy", j.JudgeWorkloadStorage(context.Background(), in), "EFFECT_JUDGEMENT=legacy")
}
