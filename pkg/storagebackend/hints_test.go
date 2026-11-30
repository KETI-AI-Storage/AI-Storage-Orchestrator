package storagebackend

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/gluesys"
)

var _ gluesys.Integration = (*HintBridge)(nil)

type failingAdapter struct{ Adapter }

func (failingAdapter) Name() string { return "failing" }
func (failingAdapter) Hint(context.Context, HintRequest) (HintResult, error) {
	return HintResult{Adapter: "failing", Status: StatusError, Reason: "boom"}, errors.New("boom")
}

func TestHintBridgeRecordsHonestStatus(t *testing.T) {
	dctx := gluesys.DatasetContext{WorkloadName: "w", DatasetName: "d", Namespace: "fixture-ns", PVCName: "fixture-hot"}
	cases := []struct {
		a       Adapter
		status  string
		wantErr bool
	}{
		{NewNone(), StatusNotConnected, false},
		{NewFlexA(), StatusNotConnected, false},
		{newFixtureStub(t), StatusStub, false},
		{failingAdapter{}, StatusError, true},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		b := NewHintBridge(c.a, log.New(&buf, "", 0))
		ctx := context.Background()
		errs := []error{
			b.PrepareDataset(ctx, dctx),
			b.ReleaseDatasetHint(ctx, dctx),
			b.ReportPodPlacement(ctx, dctx),
			b.ReportDatasetUsage(ctx, dctx, gluesys.DatasetUsage{Note: "n"}),
		}
		for _, err := range errs {
			if (err != nil) != c.wantErr {
				t.Fatalf("%s: err=%v wantErr=%v", c.a.Name(), err, c.wantErr)
			}
		}
		recs := b.Recorder().Recent()
		if len(recs) != 4 {
			t.Fatalf("%s: want 4 records, got %d", c.a.Name(), len(recs))
		}
		kinds := []string{HintPrepareDataset, HintReleaseDataset, HintReportPlacement, HintReportUsage}
		for i, r := range recs {
			if r.Status != c.status || r.Kind != kinds[i] || r.Adapter != c.a.Name() {
				t.Fatalf("%s record %d: %+v", c.a.Name(), i, r)
			}
		}
		if got := b.Recorder().Counts()[c.status]; got != 4 {
			t.Fatalf("%s: counts %v", c.a.Name(), b.Recorder().Counts())
		}
		out := buf.String()
		if !strings.Contains(out, "status="+c.status) || strings.Contains(out, "status=sent") {
			t.Fatalf("%s: log must carry honest status: %s", c.a.Name(), out)
		}
	}
}

func TestRecorderBounded(t *testing.T) {
	r := NewRecorder(3)
	for i := 0; i < 5; i++ {
		r.Add(HintResult{Status: StatusStub, Kind: HintReportUsage})
	}
	if len(r.Recent()) != 3 || r.Counts()[StatusStub] != 5 {
		t.Fatalf("recent=%d counts=%v", len(r.Recent()), r.Counts())
	}
}

func TestNewHintBridgeFromEnv(t *testing.T) {
	b, err := NewHintBridgeFromEnv(envOf(map[string]string{}), nil)
	if err != nil || b.Adapter().Name() != AdapterNone {
		t.Fatalf("default must be none: %v %v", b, err)
	}
	if _, err := NewHintBridgeFromEnv(envOf(map[string]string{EnvAdapter: "bogus"}), nil); err == nil {
		t.Fatal("unknown adapter must fail at start")
	}
}
