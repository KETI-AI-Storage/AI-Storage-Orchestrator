package storagebackend

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const stubNote = "stub adapter fixture value: NOT measured from any storage backend"

// stubFixture is the fixture file format (see testdata/stub-fixture.json).
type stubFixture struct {
	Note    string                       `json:"note"`
	Volumes map[string]stubFixtureVolume `json:"volumes"` // key: namespace/pvc
}

type stubFixtureVolume struct {
	Pool string   `json:"pool"`
	Tier string   `json:"tier"`
	IO   *IOStats `json:"io,omitempty"`
}

// Stub serves fixture data; every result is labelled Source="stub" and is never measured.
type Stub struct {
	path string
	fx   stubFixture
}

// NewStub loads the fixture file. A missing path or file is an error (no silent default data).
func NewStub(path string) (*Stub, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, fmt.Errorf("stub storage backend adapter needs a fixture file (%s)", EnvStubFixture)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("stub fixture: %w", err)
	}
	var fx stubFixture
	if err := json.Unmarshal(b, &fx); err != nil {
		return nil, fmt.Errorf("stub fixture %s: %w", p, err)
	}
	return &Stub{path: p, fx: fx}, nil
}

func (s *Stub) Name() string { return AdapterStub }

func (s *Stub) Capabilities() Capabilities {
	return Capabilities{Adapter: AdapterStub, TierRead: true, VolumeIO: true, Hints: true,
		Reason: "backend adapter is a stub: fixture data from " + s.path + ", not a backend connection"}
}

func (s *Stub) TierOf(_ context.Context, v Volume) (TierInfo, error) {
	e, ok := s.fx.Volumes[v.Key()]
	if !ok || (e.Pool == "" && e.Tier == "") {
		return TierInfo{}, fmt.Errorf("%w: tier for %s", ErrNoFixture, v.Key())
	}
	return TierInfo{Volume: v, Pool: e.Pool, Tier: e.Tier, Source: SourceStub, ObservedAt: time.Now(), Note: stubNote}, nil
}

func (s *Stub) VolumeIO(_ context.Context, v Volume) (IOStats, error) {
	e, ok := s.fx.Volumes[v.Key()]
	if !ok || e.IO == nil {
		return IOStats{}, fmt.Errorf("%w: io for %s", ErrNoFixture, v.Key())
	}
	io := *e.IO
	io.Source, io.ObservedAt, io.Note = SourceStub, time.Now(), stubNote
	return io, nil
}

func (s *Stub) Hint(_ context.Context, req HintRequest) (HintResult, error) {
	return HintResult{Adapter: AdapterStub, Kind: req.Kind, Status: StatusStub,
		Reason: "backend adapter is a stub: hint recorded locally, not sent to any backend", Dataset: req.Dataset, At: time.Now()}, nil
}
