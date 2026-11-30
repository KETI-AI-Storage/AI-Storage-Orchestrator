package apis

import (
	"context"
	"net/http"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/reservation"
	"github.com/gin-gonic/gin"
)

// ReservationLister lists v2.13 soft reservations (reservation.Store / reservation.Manager).
type ReservationLister interface {
	List(ctx context.Context) ([]*reservation.Reservation, error)
}

// SetReservationLister wires GET /api/v1/reservations (nil → 503).
func (h *Handler) SetReservationLister(l ReservationLister) {
	h.reservations = l
}

func (h *Handler) registerReservationRoutes(v1 *gin.RouterGroup) {
	v1.GET("/reservations", h.listReservations)
}

type reservationView struct {
	*reservation.Reservation
	Active bool `json:"active"`
}

// listReservations returns reservations (newest last) with an "active" flag evaluated now
// (prepared|committed and not past expires_at). Filters: trace_id, node, state, active=true.
func (h *Handler) listReservations(c *gin.Context) {
	if h.reservations == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reservation store is not configured"})
		return
	}
	all, err := h.reservations.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := time.Now().UTC()
	trace, node, state := strings.TrimSpace(c.Query("trace_id")), strings.TrimSpace(c.Query("node")), strings.TrimSpace(c.Query("state"))
	onlyActive := strings.EqualFold(c.Query("active"), "true")
	out := make([]reservationView, 0, len(all))
	active := 0
	for _, r := range all {
		if (trace != "" && r.TraceID != trace) || (node != "" && r.Node != node) || (state != "" && string(r.State) != state) {
			continue
		}
		isActive := r.Active(now)
		if onlyActive && !isActive {
			continue
		}
		if isActive {
			active++
		}
		out = append(out, reservationView{Reservation: r, Active: isActive})
	}
	c.JSON(http.StatusOK, gin.H{"count": len(out), "active": active, "reservations": out})
}
