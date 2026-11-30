package gluesysmock

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 모의 서버의 모든 응답은 모의 표시(헤더 + data_origin=mock + api_assumption)를 단다.

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, map[string]interface{}) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("%s: decode: %v", path, err)
	}
	return resp, body
}

func assertMockLabelled(t *testing.T, path string, resp *http.Response, body map[string]interface{}) {
	t.Helper()
	if resp.Header.Get(HeaderMock) != HeaderValue {
		t.Fatalf("%s: missing %s header", path, HeaderMock)
	}
	if body["data_origin"] != DataOrigin {
		t.Fatalf("%s: data_origin=%v", path, body["data_origin"])
	}
	if a, _ := body["api_assumption"].(string); !strings.Contains(a, "KETI assumption") || !strings.Contains(a, "pending Gluesys confirmation") {
		t.Fatalf("%s: api_assumption=%q", path, a)
	}
}

func TestEveryResponseIsMockLabelled(t *testing.T) {
	fixed := time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(NewServer(DefaultFixture(), func() time.Time { return fixed }))
	defer srv.Close()
	for _, p := range []string{"/healthz", Prefix + "/info", Prefix + "/nodes/worker-a/storage",
		Prefix + "/volumes/ns1/data/tier", Prefix + "/volumes/ns1/data/io", Prefix + "/hints", Prefix + "/nope", "/other"} {
		resp, body := get(t, srv, p)
		assertMockLabelled(t, p, resp, body)
	}
}

func TestNodeStorageDefaultFixture(t *testing.T) {
	fixed := time.Date(2026, 10, 29, 1, 2, 3, 0, time.UTC)
	srv := httptest.NewServer(NewServer(DefaultFixture(), func() time.Time { return fixed }))
	defer srv.Close()
	resp, err := http.Get(srv.URL + Prefix + "/nodes/worker-a/storage")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ns NodeStorage
	if err := json.NewDecoder(resp.Body).Decode(&ns); err != nil {
		t.Fatal(err)
	}
	if ns.Node != "worker-a" || len(ns.Tiers) != 2 || !ns.ObservedAt.Equal(fixed) {
		t.Fatalf("unexpected %+v", ns)
	}
	if ns.Tiers[1].CacheHitRatio != nil {
		t.Fatalf("HDD cache_hit_ratio must be null in the default fixture (value absent, not 0)")
	}
}

func TestUnknownNodeWithoutDefaultIs404(t *testing.T) {
	srv := httptest.NewServer(NewServer(Fixture{}, nil))
	defer srv.Close()
	resp, body := get(t, srv, Prefix+"/nodes/x/storage")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
	assertMockLabelled(t, "404", resp, body)
}

func TestHintsRecordedAndListed(t *testing.T) {
	s := NewServer(DefaultFixture(), nil)
	srv := httptest.NewServer(s)
	defer srv.Close()
	resp, err := http.Post(srv.URL+Prefix+"/hints", "application/json", strings.NewReader(`{"kind":"prepare_dataset","dataset":"d1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("want 202, got %d", resp.StatusCode)
	}
	bad, _ := http.Post(srv.URL+Prefix+"/hints", "application/json", strings.NewReader(`{}`))
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("hint without kind: want 400, got %d", bad.StatusCode)
	}
	if h := s.Hints(); len(h) != 1 || h[0].Dataset != "d1" {
		t.Fatalf("hints %+v", h)
	}
	if s.Requests()["hint_post"] != 2 {
		t.Fatalf("requests %+v", s.Requests())
	}
}

func TestLoadFixtureEmptyPathIsDefault(t *testing.T) {
	fx, err := LoadFixture("")
	if err != nil || fx.DefaultNode == nil {
		t.Fatalf("fx=%+v err=%v", fx, err)
	}
	if _, err := LoadFixture("/nonexistent/x.json"); err == nil {
		t.Fatalf("missing file must be an error")
	}
}
