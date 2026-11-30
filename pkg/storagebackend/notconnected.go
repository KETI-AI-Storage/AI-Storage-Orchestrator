package storagebackend

import (
	"context"
	"strings"
	"time"
)

// notConnected is an explicit "not connected" adapter: every call returns ErrNotConnected with the reason.
type notConnected struct {
	name, reason string
}

const (
	reasonNone    = "no storage backend adapter configured (STORAGE_BACKEND_ADAPTER=none, default)"
	reasonMantaFS = "no API spec / proto received from the MantaFS partner; gRPC transport is a KETI assumption"
	reasonFlexA   = "FlexA is installed as a CSI driver (csi.flexa.com) only; no data-plane API (tier/I/O/hint) is known"
)

// NewNone returns the default adapter (nothing configured).
func NewNone() Adapter { return &notConnected{name: AdapterNone, reason: reasonNone} }

// NewMantaFS returns the MantaFS adapter. Even with an endpoint, no request is sent: there is no
// agreed request/response format. The endpoint only appears in the reason.
func NewMantaFS(endpoint string) Adapter {
	where := "endpoint not configured"
	if e := strings.TrimSpace(endpoint); e != "" {
		where = "endpoint " + e + " configured but requests are not sent"
	}
	return &notConnected{name: AdapterMantaFS, reason: reasonMantaFS + " (" + where + ")"}
}

// NewFlexA returns the FlexA adapter (CSI-only, not connected).
func NewFlexA() Adapter { return &notConnected{name: AdapterFlexA, reason: reasonFlexA} }

func (n *notConnected) Name() string { return n.name }

func (n *notConnected) Capabilities() Capabilities {
	return Capabilities{Adapter: n.name, Reason: n.reason}
}

func (n *notConnected) err() error { return &NotConnectedError{Adapter: n.name, Reason: n.reason} }

func (n *notConnected) TierOf(context.Context, Volume) (TierInfo, error) { return TierInfo{}, n.err() }

func (n *notConnected) VolumeIO(context.Context, Volume) (IOStats, error) { return IOStats{}, n.err() }

func (n *notConnected) Hint(_ context.Context, req HintRequest) (HintResult, error) {
	return HintResult{Adapter: n.name, Kind: req.Kind, Status: StatusNotConnected, Reason: n.reason, Dataset: req.Dataset, At: time.Now()}, n.err()
}
