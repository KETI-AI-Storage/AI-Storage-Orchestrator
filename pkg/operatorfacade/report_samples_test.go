package operatorfacade

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
)

// v2.13: 보고서 판정의 원 표본(값 + 측정 시각)을 effect.report 와 [P6] 줄에 남긴다.
// 표준오차가 0 으로 나온 사이클(스케일링 cycle 10, se=+0.0%)을 표본으로 확인할 수 있어야 한다.

func sampleValues(s []types.ReportSample) []float64 {
	out := make([]float64, 0, len(s))
	for _, x := range s {
		out = append(out, x.V)
	}
	return out
}

func sameFloats(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func allTimed(s []types.ReportSample) bool {
	for _, x := range s {
		if x.T == nil || x.T.IsZero() {
			return false
		}
	}
	return len(s) > 0
}

func TestScalingReportRecordsTimedSamples(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 29, 11, 39, 2, 0, time.UTC)}
	pods := &fakePods{pods: []corev1.Pod{runningPod("a", "1", "")}}
	usage := &fakePodUsage{cpu: map[string]float64{"a": 1500}}
	s := newScalingEffect(clock, pods, usage)
	s.Report = &ReportRule{Remeasure: 300 * time.Second, Samples: 4, Interval: 15 * time.Second, ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3}
	before, _ := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 1)
	scaledAt := clock.t
	pods.pods = append(pods.pods, runningPod("b", "1", ""))
	usage.cpu = map[string]float64{"a": 750, "b": 750}
	eff := s.JudgeScaling(context.Background(), "ns", "w", "deployment", before, 1, 2, scaledAt)
	r := eff.Report
	if r == nil || eff.Effect != types.EffectImproved || r.Outcome != "success" {
		t.Fatalf("judgement changed: %+v report %+v", eff, r)
	}
	if !sameFloats(sampleValues(r.BeforeSamples), []float64{150, 150, 150}) || !sameFloats(sampleValues(r.AfterSamples), []float64{75, 75, 75, 75}) {
		t.Fatalf("samples before %+v after %+v", r.BeforeSamples, r.AfterSamples)
	}
	if !allTimed(r.BeforeSamples) || !allTimed(r.AfterSamples) {
		t.Fatalf("every sample needs its measurement time: %+v %+v", r.BeforeSamples, r.AfterSamples)
	}
	if got := r.BeforeSamples[1].T.Sub(*r.BeforeSamples[0].T); got != 15*time.Second {
		t.Fatalf("before samples 15 s apart, got %s", got)
	}
	if !r.AfterSamples[0].T.After(scaledAt.Add(299 * time.Second)) {
		t.Fatalf("after sample time %s must be after the remeasure delay", r.AfterSamples[0].T)
	}
	if r.ControlBeforeSamples != nil || r.ControlAfterSamples != nil {
		t.Fatalf("no control group for scaling: %+v", r)
	}
	line := eff.P6Line("Completed", "")
	for _, want := range []string{"before_samples=150@11:39:02,150@11:39:17,150@11:39:32", "after_samples=75@11:44:32,"} {
		if !strings.Contains(line, want) {
			t.Fatalf("[P6] line missing %q:\n%s", want, line)
		}
	}
}

func TestMigrationReportRecordsTimedSamplesAndControl(t *testing.T) {
	u := &seqUsage{nodes: map[string][]float64{
		"node-source": {89, 60, 61, 59, 60},
		"node-c":      {50, 50, 51, 49, 50},
		"node-target": {20, 40, 40, 40, 40},
	}, podCPU: []float64{1000, 1500}}
	s := reportLoop(t, u, []string{"node-source", "node-target", "node-c"})
	plan := cpuPlan()
	plan.Parameters["before_samples_pct"] = []interface{}{90.0, 91.0}
	res, err := s.Execute(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	r := res.Effect.Report
	if r == nil || res.Effect.Classification != "IMPROVED" || r.Outcome != "success" {
		t.Fatalf("judgement changed: %+v %+v", res.Effect, r)
	}
	if !sameFloats(sampleValues(r.BeforeSamples), []float64{90, 91, 89}) || !sameFloats(sampleValues(r.AfterSamples), []float64{60, 61, 59, 60}) {
		t.Fatalf("samples before %+v after %+v", r.BeforeSamples, r.AfterSamples)
	}
	// 정책 엔진 표본은 측정 시각을 받지 못한다(시각 없음), 이번 실측은 시각이 있다.
	if r.BeforeSamples[0].T != nil || r.BeforeSamples[2].T == nil || !allTimed(r.AfterSamples) {
		t.Fatalf("sample times: before %+v after %+v", r.BeforeSamples, r.AfterSamples)
	}
	if !sameFloats(sampleValues(r.ControlBeforeSamples), []float64{50}) || len(r.ControlAfterSamples) != 4 || !allTimed(r.ControlBeforeSamples) || !allTimed(r.ControlAfterSamples) {
		t.Fatalf("control samples %+v / %+v", r.ControlBeforeSamples, r.ControlAfterSamples)
	}
	// 계획 파라미터가 JSON 저장소를 거친 뒤에도 같은 판정·표본이 나와야 한다.
	line := reportSuffix(r)
	for _, want := range []string{" before_samples=90,91,89@", " after_samples=60@", " control_before_samples=50@", " control_after_samples="} {
		if !strings.Contains(line, want) {
			t.Fatalf("[P6] suffix missing %q:\n%s", want, line)
		}
	}
}

func TestWorkloadStorageReportRecordsSnapshotTimes(t *testing.T) {
	acted := time.Date(2026, 10, 29, 2, 0, 0, 0, time.UTC)
	f := &fakeTraceSnapshots{snaps: waitSeries("wl/trainer-0", acted, []float64{0.40, 0.41, 0.39}, []float64{0.20, 0.21, 0.19})}
	j, _ := storageJudge(f, acted)
	got := j.JudgeWorkloadStorage(context.Background(), controller.WorkloadStorageEffectInput{Operator: "caching", TraceID: "tr-1", Pod: "wl/trainer-0", ActedAt: acted})
	r := got.Report
	if got.Effect != types.EffectImproved || r == nil || !sameFloats(sampleValues(r.BeforeSamples), []float64{0.40, 0.41, 0.39}) || !allTimed(r.AfterSamples) {
		t.Fatalf("%+v %+v", got, r)
	}
	if !r.BeforeSamples[0].T.Equal(acted.Add(-180 * time.Second)) {
		t.Fatalf("before sample time = collected_at, got %s", r.BeforeSamples[0].T)
	}
	if !strings.Contains(r.Text(), "before_samples=0.4@01:57:00,0.41@01:58:00,0.39@01:59:00") {
		t.Fatalf("text %s", r.Text())
	}
}

func TestReportJudgementSamplesAreOptionalJSON(t *testing.T) {
	var old types.ReportJudgement
	if err := json.Unmarshal([]byte(`{"outcome":"success","control":"none","samples_before":3,"samples_after":4}`), &old); err != nil || old.BeforeSamples != nil {
		t.Fatalf("old JSON: %v %+v", err, old)
	}
	b, _ := json.Marshal(old)
	if strings.Contains(string(b), "samples\":[") || strings.Contains(string(b), "_samples\"") {
		t.Fatalf("empty sample arrays must be omitted: %s", b)
	}
	if strings.Contains(old.Text(), "before_samples=") {
		t.Fatalf("no samples, no field: %s", old.Text())
	}
	at := time.Date(2026, 10, 29, 2, 39, 2, 0, time.FixedZone("KST", 9*3600))
	j := types.ReportJudgement{BeforeSamples: []types.ReportSample{{T: &at, V: 149.8312}, {V: 150}}}
	b, _ = json.Marshal(j)
	if !strings.Contains(string(b), `"before_samples":[{"t":"2026-10-29T02:39:02+09:00","v":149.8312},{"v":150}]`) {
		t.Fatalf("json %s", b)
	}
	// [P6] 표기는 유효숫자 4자리, UTC 시각(KST 02:39:02 = UTC 17:39:02), 시각이 없으면 값만.
	if !strings.Contains(j.Text(), "before_samples=149.8@17:39:02,150") {
		t.Fatalf("text %s", j.Text())
	}
	c := j.Clone()
	c.BeforeSamples[0].V = 1
	if j.BeforeSamples[0].V != 149.8312 {
		t.Fatal("Clone must copy sample arrays")
	}
}
