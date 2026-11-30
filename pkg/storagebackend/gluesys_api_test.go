package storagebackend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestGluesysAPIInactiveDoesNotDial(t *testing.T) {
	g, err := NewGluesysAPI(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	ns, err := g.QueryNodeStorage(context.Background(), "n1")
	if err == nil || ns.Source != SourceNone || len(ns.Tiers) != 0 {
		t.Fatalf("ns %+v err %v", ns, err)
	}
}

func TestGluesysAPIReadsPoolCapacity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method %s", r.Method)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth missing")
		}
		switch r.URL.Path {
		case "/lustre/cluster/list":
			_, _ = w.Write([]byte(`{"clusters":[{"name":"clstvol"}]}`))
		case "/lustre/cluster/clstvol/volume/list":
			_, _ = w.Write([]byte(`{"pools":[{"name":"clstvol.nvmepool","capacity_bytes":100,"used_bytes":75},{"name":"clstvol.coldpool","capacity_bytes":200,"free_bytes":26},{"name":"other","capacity_bytes":1,"free_bytes":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := NewGluesysAPI(func(k string) string {
		switch k {
		case EnvGluesysBase:
			return srv.URL
		case EnvGluesysTokenFile:
			return token
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	g.client = srv.Client()
	ns, err := g.QueryNodeStorage(context.Background(), "gpu-node1")
	if err != nil {
		t.Fatal(err)
	}
	if !ns.IsMeasured() || len(ns.Tiers) != 2 || *ns.Tiers[0].FreeBytes != 25 || *ns.Tiers[1].FreeBytes != 26 {
		t.Fatalf("ns %+v free0 %v", ns, ns.Tiers)
	}
	if ns.Tiers[0].MaxIOPS != nil {
		t.Fatal("iops invented")
	}
}

func TestVolumeListWithoutCapacityDoesNotInvent(t *testing.T) {
	tiers, reason, err := tiersFromVolumeList([]byte(`{"volumes":[{"name":"clstvol.nvmepool"}]}`), "nvmepool", "coldpool")
	if err != nil || len(tiers) != 0 || reason == "" {
		t.Fatalf("tiers %v reason %q err %v", tiers, reason, err)
	}
}
