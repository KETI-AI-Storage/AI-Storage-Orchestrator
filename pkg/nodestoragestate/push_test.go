package nodestoragestate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPushWithoutTokenIs404(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/node-storage-states", strings.NewReader(`{"node":"n"}`))
	rec := httptest.NewRecorder()
	Push{}.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestPushRejectsWrongToken(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/node-storage-states", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	Push{Token: "secret"}.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("token leaked: %s", rec.Body.String())
	}
}

func TestPushWritesCapacityOnly(t *testing.T) {
	ap := &recordingApplier{}
	body := `{"node":"gpu-node1","tiers":[{"tier":"NVME","capacity_bytes":10,"free_bytes":4},{"tier":"HDD","capacity_bytes":20,"free_bytes":3}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/node-storage-states", strings.NewReader(body))
	req.Header.Set("X-Node-Storage-Token", "secret")
	rec := httptest.NewRecorder()
	Push{Token: "secret", Apply: ap}.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(ap.objs) != 1 {
		t.Fatalf("code %d objs %d body %s", rec.Code, len(ap.objs), rec.Body.String())
	}
	st := ap.objs[0].Status
	if st.Provider != "push" || st.Source != "backend" || len(st.Tiers) != 2 || st.Tiers[0].MaxIOPS != nil {
		t.Fatalf("status %+v", st)
	}
	if *st.Tiers[0].CapacityBytes != 10 || *st.Tiers[1].FreeBytes != 3 {
		t.Fatalf("bytes %+v %+v", st.Tiers[0], st.Tiers[1])
	}
}

func TestDecodePushRejectsMissingCapacity(t *testing.T) {
	if _, err := DecodePush([]byte(`{"node":"n","tiers":[{"tier":"NVME"}]}`)); err == nil {
		t.Fatal("capacity must be required")
	}
	_ = context.Background()
}
