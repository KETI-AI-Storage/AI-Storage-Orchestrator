package apis

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/reservation"
	"github.com/gin-gonic/gin"
)

func TestReservationsEndpointListsWithActiveFlagAndFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := reservation.NewMemoryStore()
	now := time.Now().UTC()
	_ = store.Create(context.Background(), &reservation.Reservation{ID: "rsv-a", TraceID: "tr-a", Node: "w2", State: reservation.StatePrepared, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	_ = store.Create(context.Background(), &reservation.Reservation{ID: "rsv-b", TraceID: "tr-b", Node: "w2", State: reservation.StateReleased, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	_ = store.Create(context.Background(), &reservation.Reservation{ID: "rsv-c", TraceID: "tr-a", Node: "w3", State: reservation.StatePrepared, CreatedAt: now, ExpiresAt: now.Add(-time.Minute)})
	h := &Handler{}
	h.SetReservationLister(store)
	r := gin.New()
	h.registerReservationRoutes(r.Group("/api/v1"))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/reservations?trace_id=tr-a", nil))
	var got struct {
		Count        int `json:"count"`
		Active       int `json:"active"`
		Reservations []struct {
			ID     string `json:"id"`
			State  string `json:"state"`
			Active bool   `json:"active"`
		} `json:"reservations"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	if got.Count != 2 || got.Active != 1 || got.Reservations[0].ID != "rsv-a" || !got.Reservations[0].Active || got.Reservations[1].Active {
		t.Fatalf("body=%s (expired-by-TTL rsv-c must be reported inactive)", w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/reservations?active=true", nil))
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Count != 1 || got.Reservations[0].ID != "rsv-a" {
		t.Fatalf("active filter body=%s", w.Body.String())
	}
}

func TestReservationsEndpointUnavailableWithoutStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	r := gin.New()
	h.registerReservationRoutes(r.Group("/api/v1"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/reservations", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d", w.Code)
	}
}
