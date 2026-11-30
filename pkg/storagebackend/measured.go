package storagebackend

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"ai-storage-orchestrator/pkg/tier"
)

// Availability is the caller-side verdict on backend data.
type Availability struct {
	Available bool   `json:"available"`
	Status    string `json:"availability"` // available | unavailable
	Reason    string `json:"reason,omitempty"`
}

func unavailableBecause(source string, err error) Availability {
	why := ""
	switch {
	case err != nil && errors.Is(err, ErrNotConnected):
		why = "storage backend not connected: " + err.Error()
	case err != nil:
		why = "storage backend data unavailable: " + err.Error()
	case source == SourceStub:
		why = "backend adapter is a stub (fixture data, not measured)"
	case source == SourceMock:
		why = "backend adapter is gluesys-mock (KETI-assumed API mock server, source=mock, not measured)"
	default:
		why = fmt.Sprintf("storage backend data source %q is not measured", source)
	}
	return Availability{Status: "unavailable", Reason: why}
}

// TierAvailability: only a measured (source=backend) result with a pool or tier is available.
func TierAvailability(info TierInfo, err error) Availability {
	if err != nil || !IsMeasured(info.Source) {
		return unavailableBecause(info.Source, err)
	}
	if info.Pool == "" && info.Tier == "" {
		return Availability{Status: "unavailable", Reason: "storage backend returned no pool/tier"}
	}
	return Availability{Available: true, Status: "available"}
}

// IOAvailability: only measured (source=backend) I/O is available.
func IOAvailability(io IOStats, err error) Availability {
	if err != nil || !IsMeasured(io.Source) {
		return unavailableBecause(io.Source, err)
	}
	return Availability{Available: true, Status: "available"}
}

// MeasuredIO returns io only when it is measured.
func MeasuredIO(io IOStats, err error) (IOStats, bool) {
	if !IOAvailability(io, err).Available {
		return IOStats{}, false
	}
	return io, true
}

// TierReading asks a for v's tier and converts the answer into a tier.Reading for tier/P3 callers.
func TierReading(ctx context.Context, a Adapter, v Volume, m *tier.Mapping) tier.Reading {
	info, err := a.TierOf(ctx, v)
	return TierReadingFromInfo(info, err, v, m)
}

// TierReadingFromInfo converts a TierOf answer. Stub / not-connected / error results become
// Tier=unknown with the reason; the stub's fixture value is named in the reason, never in Tier/Pool.
func TierReadingFromInfo(info TierInfo, err error, v Volume, m *tier.Mapping) tier.Reading {
	r := tier.Reading{Namespace: v.Namespace, PVC: v.PVC, PV: v.PV, StorageClass: v.StorageClass, Path: v.Path,
		Tier: tier.Unknown, Source: info.Source, Basis: "storage-backend-adapter"}
	if r.Source == "" {
		r.Source = "storage-backend"
	}
	av := TierAvailability(info, err)
	if !av.Available {
		r.Reason = "tier unavailable (not measured): " + av.Reason
		if info.Source == SourceStub {
			r.Reason += fmt.Sprintf("; fixture pool=%q tier=%q ignored", info.Pool, info.Tier)
		}
		return r
	}
	if m != nil && info.Pool != "" {
		if t, ok := m.TierOfPool(info.Pool); ok {
			r.Tier, r.Pool = t, info.Pool
			return r
		}
		r.Reason = fmt.Sprintf("tier unavailable: backend pool %q is not in the tier mapping", info.Pool)
		return r
	}
	switch tier.Tier(info.Tier) {
	case tier.Tier1, tier.Tier2:
		r.Tier, r.Pool = tier.Tier(info.Tier), info.Pool
	default:
		r.Reason = fmt.Sprintf("tier unavailable: backend tier %q not recognised", info.Tier)
	}
	return r
}

// TiersForMatch is the P3 Match NodeCapability.Tiers contribution of a reading: empty unless
// the tier was actually judged (so tier_fit stays unavailable for stub / not-connected data).
func TiersForMatch(r tier.Reading) []string {
	if r.Tier == tier.Tier1 || r.Tier == tier.Tier2 {
		return []string{string(r.Tier)}
	}
	return nil
}

// VolumeFromPV builds a Volume from Kubernetes objects (pv may be nil while the claim is unbound).
func VolumeFromPV(pvc *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) Volume {
	var v Volume
	if pvc != nil {
		v.Namespace, v.PVC = pvc.Namespace, pvc.Name
		if pvc.Spec.StorageClassName != nil {
			v.StorageClass = *pvc.Spec.StorageClassName
		}
	}
	if pv != nil {
		v.PV, v.Path = pv.Name, tier.PVPath(pv)
		if v.StorageClass == "" {
			v.StorageClass = pv.Spec.StorageClassName
		}
		if pv.Spec.CSI != nil {
			v.CSIDriver, v.VolumeHandle = pv.Spec.CSI.Driver, pv.Spec.CSI.VolumeHandle
		}
	}
	return v
}
