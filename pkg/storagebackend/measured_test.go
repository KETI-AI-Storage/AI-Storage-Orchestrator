package storagebackend

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/matching"
	"ai-storage-orchestrator/pkg/tier"
)

func testMapping(t *testing.T) *tier.Mapping {
	t.Helper()
	m, err := tier.LoadMapping("../../configs/tier-mapping-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStubTierNeverMeasured(t *testing.T) {
	a := newFixtureStub(t)
	info, err := a.TierOf(context.Background(), hot)
	av := TierAvailability(info, err)
	if av.Available || av.Status != "unavailable" || !strings.Contains(av.Reason, "backend adapter is a stub") {
		t.Fatalf("stub tier must be unavailable with stub reason: %+v", av)
	}
	r := TierReading(context.Background(), a, hot, testMapping(t))
	if r.Tier != tier.Unknown || r.Pool != "" || r.Source != SourceStub {
		t.Fatalf("stub tier must not become a tier reading: %+v", r)
	}
	if !strings.Contains(r.Reason, "backend adapter is a stub") || !strings.Contains(r.Reason, "nvmepool") {
		t.Fatalf("reason must say stub and name the fixture value for transparency: %q", r.Reason)
	}
}

func TestNotConnectedTierIsUnavailable(t *testing.T) {
	for _, a := range []Adapter{NewNone(), NewMantaFS("m:1"), NewFlexA()} {
		r := TierReading(context.Background(), a, hot, testMapping(t))
		if r.Tier != tier.Unknown || !strings.Contains(r.Reason, "not connected") {
			t.Fatalf("%s: want unknown tier with not connected reason, got %+v", a.Name(), r)
		}
		info, err := a.TierOf(context.Background(), hot)
		if av := TierAvailability(info, err); av.Available || av.Status != "unavailable" {
			t.Fatalf("%s: %+v", a.Name(), av)
		}
	}
}

func TestOnlyBackendSourceIsMeasured(t *testing.T) {
	if IsMeasured(SourceStub) || IsMeasured("") || IsMeasured("fixture") {
		t.Fatal("only source=backend counts as measured")
	}
	if !IsMeasured(SourceBackend) {
		t.Fatal("source=backend is measured")
	}
	// A future real adapter that labels data source=backend is mapped through the tier mapping.
	av := TierAvailability(TierInfo{Source: SourceBackend, Pool: "nvmepool"}, nil)
	if !av.Available {
		t.Fatalf("backend-sourced tier must be available: %+v", av)
	}
	if av := TierAvailability(TierInfo{}, errors.New("boom")); av.Available || !strings.Contains(av.Reason, "boom") {
		t.Fatalf("error must be unavailable with reason: %+v", av)
	}
}

func TestStubIONeverMeasured(t *testing.T) {
	a := newFixtureStub(t)
	io, err := a.VolumeIO(context.Background(), hot)
	av := IOAvailability(io, err)
	if av.Available || !strings.Contains(av.Reason, "backend adapter is a stub") {
		t.Fatalf("stub io must be unavailable: %+v", av)
	}
	if _, ok := MeasuredIO(io, err); ok {
		t.Fatal("stub io must not be returned as measured")
	}
	_, err = NewFlexA().VolumeIO(context.Background(), hot)
	if _, ok := MeasuredIO(IOStats{}, err); ok {
		t.Fatal("not-connected io must not be measured")
	}
}

// End to end: stub tier data fed through the provided conversion into P3 Match must leave
// tier_fit unavailable (never a scored, measured component).
func TestStubTierNeverBecomesMeasuredTierFit(t *testing.T) {
	m := testMapping(t)
	r := TierReading(context.Background(), newFixtureStub(t), hot, m)
	eng := matching.Engine{Weights: map[string]float64{"tier_fit": 1}}
	res := eng.Score(matching.Input{
		RequiredTier: "NVME",
		TierMapping:  m,
		Nodes:        []matching.NodeCapability{{Node: "node-a", Tiers: TiersForMatch(r)}},
	})
	if len(res.Candidates) != 1 {
		t.Fatalf("want 1 candidate, got %+v", res)
	}
	tf := res.Candidates[0].Components.TierFit
	if tf.Availability != "unavailable" || tf.Score != nil {
		t.Fatalf("stub-derived tier_fit must be unavailable, got %+v", tf)
	}
	// Control: a measured (backend-sourced) reading does become tier_fit.
	measured := TierReadingFromInfo(TierInfo{Source: SourceBackend, Pool: "nvmepool"}, nil, hot, m)
	res = eng.Score(matching.Input{RequiredTier: "NVME", TierMapping: m,
		Nodes: []matching.NodeCapability{{Node: "node-a", Tiers: TiersForMatch(measured)}}})
	if tf := res.Candidates[0].Components.TierFit; tf.Availability != "available" {
		t.Fatalf("control: measured tier must be available, got %+v", tf)
	}
}
