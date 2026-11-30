package storagebackend

import (
	"context"
	"errors"
	"strings"
	"testing"
)

var hot = Volume{Namespace: "fixture-ns", PVC: "fixture-hot"}

func newFixtureStub(t *testing.T) Adapter {
	t.Helper()
	a, err := NewStub("testdata/stub-fixture.json")
	if err != nil {
		t.Fatalf("NewStub: %v", err)
	}
	return a
}

// Contract: every adapter must answer every method without panicking, and either
// return an error or label the result with its source. Run against stub + not-connected adapters.
func TestAdapterContract(t *testing.T) {
	adapters := []Adapter{newFixtureStub(t), NewNone(), NewMantaFS(""), NewFlexA()}
	for _, a := range adapters {
		t.Run(a.Name(), func(t *testing.T) {
			ctx := context.Background()
			caps := a.Capabilities()
			if caps.Adapter != a.Name() {
				t.Fatalf("capabilities adapter %q != name %q", caps.Adapter, a.Name())
			}
			if caps.Connected {
				t.Fatalf("no adapter is connected to a real backend in this release")
			}
			if strings.TrimSpace(caps.Reason) == "" {
				t.Fatalf("not-connected capabilities must carry a reason")
			}
			ti, err := a.TierOf(ctx, hot)
			if err == nil && ti.Source == "" {
				t.Fatalf("TierOf result without source")
			}
			io, err := a.VolumeIO(ctx, hot)
			if err == nil && io.Source == "" {
				t.Fatalf("VolumeIO result without source")
			}
			hr, _ := a.Hint(ctx, HintRequest{Kind: HintPrepareDataset, Namespace: "fixture-ns", PVC: "fixture-hot"})
			if hr.Status == StatusSent {
				t.Fatalf("%s reported status sent but nothing can be sent in this release", a.Name())
			}
			if hr.Adapter != a.Name() || hr.Reason == "" {
				t.Fatalf("hint result must name adapter and reason: %+v", hr)
			}
		})
	}
}

func TestStubServesFixtureLabelledStub(t *testing.T) {
	a := newFixtureStub(t)
	ti, err := a.TierOf(context.Background(), hot)
	if err != nil {
		t.Fatalf("TierOf: %v", err)
	}
	if ti.Source != SourceStub || ti.Pool != "nvmepool" || ti.Tier != "Tier1" {
		t.Fatalf("unexpected tier info %+v", ti)
	}
	if !strings.Contains(ti.Note, "NOT measured") {
		t.Fatalf("stub tier note must say not measured: %q", ti.Note)
	}
	io, err := a.VolumeIO(context.Background(), hot)
	if err != nil || io.Source != SourceStub || io.ReadBytes != 1000 || io.WindowSeconds != 60 {
		t.Fatalf("unexpected io %+v err=%v", io, err)
	}
	if _, err := a.VolumeIO(context.Background(), Volume{Namespace: "fixture-ns", PVC: "fixture-cold"}); !errors.Is(err, ErrNoFixture) {
		t.Fatalf("fixture without io must return ErrNoFixture, got %v", err)
	}
	if _, err := a.TierOf(context.Background(), Volume{Namespace: "x", PVC: "y"}); !errors.Is(err, ErrNoFixture) {
		t.Fatalf("missing fixture must return ErrNoFixture, got %v", err)
	}
	hr, err := a.Hint(context.Background(), HintRequest{Kind: HintReleaseDataset})
	if err != nil || hr.Status != StatusStub {
		t.Fatalf("stub hint must be status stub without error: %+v %v", hr, err)
	}
}

func TestStubRequiresFixture(t *testing.T) {
	if _, err := NewStub(""); err == nil {
		t.Fatal("stub without fixture path must fail (no silent default data)")
	}
	if _, err := NewStub("testdata/does-not-exist.json"); err == nil {
		t.Fatal("stub with missing fixture must fail")
	}
}

func TestNotConnectedAdapters(t *testing.T) {
	cases := []struct {
		a      Adapter
		reason string
	}{
		{NewNone(), "STORAGE_BACKEND_ADAPTER=none"},
		{NewMantaFS(""), "no API spec"},
		{NewMantaFS("manta.example:1234"), "manta.example:1234"},
		{NewFlexA(), "CSI"},
	}
	for _, c := range cases {
		ctx := context.Background()
		_, err := c.a.TierOf(ctx, hot)
		if !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), c.reason) {
			t.Fatalf("%s TierOf: want ErrNotConnected with %q, got %v", c.a.Name(), c.reason, err)
		}
		if _, err := c.a.VolumeIO(ctx, hot); !errors.Is(err, ErrNotConnected) {
			t.Fatalf("%s VolumeIO: want ErrNotConnected, got %v", c.a.Name(), err)
		}
		hr, err := c.a.Hint(ctx, HintRequest{Kind: HintReportUsage})
		if !errors.Is(err, ErrNotConnected) || hr.Status != StatusNotConnected {
			t.Fatalf("%s Hint: want not_connected, got %+v %v", c.a.Name(), hr, err)
		}
	}
}
