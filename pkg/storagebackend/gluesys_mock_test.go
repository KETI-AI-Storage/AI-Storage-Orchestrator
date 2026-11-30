package storagebackend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/storagebackend/gluesysmock"
	"ai-storage-orchestrator/pkg/tier"
)

// v2.13: gluesys-mock 어댑터는 KETI 가정 API(assumed-api v0)를 쓰는 모의 서버에만 붙는다.
// 모든 값은 source=mock·quality=mock 이고, 명시적 시험 스위치 없이는 실측으로 쓰이지 않는다.

func newMockAdapter(t *testing.T) (*GluesysMock, *gluesysmock.Server) {
	t.Helper()
	s := gluesysmock.NewServer(gluesysmock.DefaultFixture(), nil)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	a, err := NewGluesysMock(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return a, s
}

func TestSelectGluesysMock(t *testing.T) {
	if _, err := Select(envOf(map[string]string{EnvAdapter: AdapterGluesysMock})); err == nil || !strings.Contains(err.Error(), EnvGluesysMockEndpoint) {
		t.Fatalf("gluesys-mock without endpoint must be an error naming %s, got %v", EnvGluesysMockEndpoint, err)
	}
	a, err := Select(envOf(map[string]string{EnvAdapter: "gluesys-mock", EnvGluesysMockEndpoint: "http://mock:8090"}))
	if err != nil || a.Name() != AdapterGluesysMock {
		t.Fatalf("a=%v err=%v", a, err)
	}
	caps := a.Capabilities()
	if caps.Connected || !strings.Contains(caps.Reason, "mock") {
		t.Fatalf("mock adapter must never claim a backend connection: %+v", caps)
	}
}

func TestGluesysMockNodeStorageIsMockNotMeasured(t *testing.T) {
	a, _ := newMockAdapter(t)
	ns, err := a.QueryNodeStorage(context.Background(), "worker-a")
	if err != nil {
		t.Fatal(err)
	}
	if ns.Source != SourceMock || len(ns.Tiers) != 2 || ns.StorageNodeID == "" || ns.RackID == "" {
		t.Fatalf("unexpected %+v", ns)
	}
	if ns.Quality.StorageNodeID != QualityMock || ns.Quality.RackID != QualityMock {
		t.Fatalf("node quality must be mock: %+v", ns.Quality)
	}
	nvme, hdd := ns.Tiers[0], ns.Tiers[1]
	if nvme.FreeBytes == nil || nvme.Quality.FreeBytes != QualityMock || nvme.Quality.MaxThroughputBps != QualityMock {
		t.Fatalf("present values must be quality=mock: %+v", nvme)
	}
	if hdd.CacheHitRatio != nil || hdd.Quality.CacheHitRatio != QualityMissing {
		t.Fatalf("absent value must stay nil with quality=missing: %+v", hdd)
	}
	if !strings.Contains(ns.Reason, "mock") || !strings.Contains(ns.Reason, "KETI assumption") {
		t.Fatalf("reason must say mock + KETI assumption: %q", ns.Reason)
	}
	if ns.IsMeasured() {
		t.Fatalf("mock data must never be measured by default")
	}
	if !ns.IsMeasuredUnder(MeasuredPolicy{AllowMock: true}) {
		t.Fatalf("explicit test-only policy must let mock count")
	}
}

func TestGluesysMockTierAndIOUnavailableByDefault(t *testing.T) {
	a, _ := newMockAdapter(t)
	v := Volume{Namespace: "ns1", PVC: "data"}
	info, err := a.TierOf(context.Background(), v)
	if err != nil || info.Source != SourceMock || info.Pool != "coldpool" {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	if av := TierAvailability(info, err); av.Available || !strings.Contains(av.Reason, "mock") {
		t.Fatalf("mock tier must be unavailable by default: %+v", av)
	}
	r := TierReadingFromInfo(info, err, v, nil)
	if r.Tier != tier.Unknown {
		t.Fatalf("mock tier must not become a judged tier: %+v", r)
	}
	if av := TierAvailabilityUnder(MeasuredPolicy{AllowMock: true}, info, err); !av.Available {
		t.Fatalf("test-only policy: %+v", av)
	}
	io, err := a.VolumeIO(context.Background(), v)
	if err != nil || io.Source != SourceMock || io.ReadBytes == 0 {
		t.Fatalf("io=%+v err=%v", io, err)
	}
	if _, ok := MeasuredIO(io, err); ok {
		t.Fatalf("mock io must not be measured")
	}
	if av := IOAvailabilityUnder(MeasuredPolicy{AllowMock: true}, io, err); !av.Available {
		t.Fatalf("test-only policy io: %+v", av)
	}
}

func TestGluesysMockHintStatusMock(t *testing.T) {
	a, s := newMockAdapter(t)
	res, err := a.Hint(context.Background(), HintRequest{Kind: HintPrepareDataset, Dataset: "d1", Namespace: "ns1"})
	if err != nil || res.Status != StatusMock || !strings.Contains(res.Reason, "mock") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if h := s.Hints(); len(h) != 1 || h[0].Kind != HintPrepareDataset || h[0].Dataset != "d1" {
		t.Fatalf("mock server hints %+v", h)
	}
	// HintBridge: mock 은 기대된 결과(오류 아님), sent 로 세지 않는다.
	b := NewHintBridge(a, nil)
	if err := b.send(context.Background(), HintRequest{Kind: HintReleaseDataset}); err != nil {
		t.Fatal(err)
	}
	if c := b.Recorder().Counts(); c[StatusMock] != 1 || c[StatusSent] != 0 {
		t.Fatalf("counts %+v", c)
	}
}

// 실제 Gluesys(또는 모의 표시 없는 아무 서버)를 가리키면 읽지도 쓰지도 않는다.
func TestGluesysMockRefusesNonMockEndpoint(t *testing.T) {
	var posts int
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data_origin":"mock","node":"worker-a","tiers":[{"tier":"NVME","free_bytes":1}]}`))
	}))
	defer real.Close()
	a, err := NewGluesysMock(real.URL, real.Client())
	if err != nil {
		t.Fatal(err)
	}
	ns, err := a.QueryNodeStorage(context.Background(), "worker-a")
	if err == nil || !errors.Is(err, ErrNotMockServer) {
		t.Fatalf("want ErrNotMockServer, got %v", err)
	}
	if len(ns.Tiers) != 0 || ns.Quality.StorageNodeID != QualityMissing {
		t.Fatalf("no value may be taken from a non-mock endpoint: %+v", ns)
	}
	res, err := a.Hint(context.Background(), HintRequest{Kind: HintPrepareDataset})
	if err == nil || res.Status != StatusError {
		t.Fatalf("hint to non-mock endpoint: res=%+v err=%v", res, err)
	}
	if posts != 0 {
		t.Fatalf("no POST may reach a non-mock endpoint (preflight must stop it), got %d", posts)
	}
}

func TestGluesysMockServerDownIsErrorNotValue(t *testing.T) {
	srv := httptest.NewServer(gluesysmock.NewServer(gluesysmock.DefaultFixture(), nil))
	url := srv.URL
	srv.Close()
	a, err := NewGluesysMock(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.TierOf(context.Background(), Volume{Namespace: "n", PVC: "p"}); err == nil {
		t.Fatalf("down server must be an error")
	}
	ns, err := a.QueryNodeStorage(context.Background(), "w")
	if err == nil || len(ns.Tiers) != 0 {
		t.Fatalf("down server: ns=%+v err=%v", ns, err)
	}
}

func TestMeasuredPolicyFromEnv(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want bool
	}{
		{map[string]string{}, false},
		{map[string]string{EnvMockAsMeasured: "true"}, false}, // 어댑터가 gluesys-mock 이 아니면 무시
		{map[string]string{EnvAdapter: AdapterGluesysMock}, false},
		{map[string]string{EnvAdapter: AdapterGluesysMock, EnvMockAsMeasured: "true"}, true},
	}
	for _, c := range cases {
		if p := MeasuredPolicyFromEnv(envOf(c.env)); p.AllowMock != c.want {
			t.Fatalf("env %v: AllowMock=%v want %v", c.env, p.AllowMock, c.want)
		}
	}
	if (MeasuredPolicy{}).Counts(SourceMock) || !(MeasuredPolicy{}).Counts(SourceBackend) || (MeasuredPolicy{AllowMock: true}).Counts(SourceStub) {
		t.Fatalf("policy counts wrong")
	}
}

func TestRouterAcceptsGluesysMockRoute(t *testing.T) {
	r, err := RouterFromEnv(envOf(map[string]string{EnvCSIAdapters: "csi.flexa.com=gluesys-mock"}))
	if err != nil {
		t.Fatal(err)
	}
	if name, _ := r.AdapterFor(Volume{CSIDriver: "csi.flexa.com"}); name != AdapterGluesysMock {
		t.Fatalf("route %q", name)
	}
}
