package storagebackend

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Environment keys.
const (
	EnvAdapter         = "STORAGE_BACKEND_ADAPTER"      // none|stub|mantafs|flexa|gluesys-mock|lustre|gluesys-api|push (default none)
	EnvStubFixture     = "STORAGE_BACKEND_STUB_FIXTURE" // stub fixture file (required for stub)
	EnvMantaFSEndpoint = "MANTAFS_ENDPOINT"             // reported only; no request is sent without an API spec
	EnvCSIAdapters     = "STORAGE_BACKEND_CSI_ADAPTERS" // csi-driver=adapter,... (default csi.flexa.com=flexa)
	EnvSCAdapters      = "STORAGE_BACKEND_SC_ADAPTERS"  // storage-class=adapter,... (default empty; wins over CSI)
)

// DefaultCSIAdapters is the only route known from the field: the partner-installed FlexA CSI driver.
// No CSI driver name is known for MantaFS, so none is assumed.
const DefaultCSIAdapters = "csi.flexa.com=" + AdapterFlexA

// Select picks the adapter from STORAGE_BACKEND_ADAPTER (default none).
func Select(env func(string) string) (Adapter, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	switch kind := strings.ToLower(get(EnvAdapter)); kind {
	case "", AdapterNone:
		return NewNone(), nil
	case AdapterStub:
		return NewStub(get(EnvStubFixture))
	case AdapterMantaFS:
		return NewMantaFS(get(EnvMantaFSEndpoint)), nil
	case AdapterFlexA:
		return NewFlexA(), nil
	case AdapterGluesysMock:
		var client *http.Client
		if raw := get(EnvGluesysMockTimeout); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("%s=%q: want a positive duration", EnvGluesysMockTimeout, raw)
			}
			client = &http.Client{Timeout: d}
		}
		return NewGluesysMock(get(EnvGluesysMockEndpoint), client)
	case AdapterLustre:
		return NewLustre(env), nil
	case AdapterGluesysAPI:
		return NewGluesysAPI(env)
	case AdapterPush:
		return NewPushOnly(), nil
	default:
		return nil, fmt.Errorf("unknown %s %q (none|stub|mantafs|flexa|gluesys-mock|lustre|gluesys-api|push)", EnvAdapter, kind)
	}
}

// Router maps a volume's StorageClass / CSI driver to the adapter that would own it.
type Router struct {
	StorageClasses map[string]string
	CSIDrivers     map[string]string
}

// RouterFromEnv parses STORAGE_BACKEND_SC_ADAPTERS and STORAGE_BACKEND_CSI_ADAPTERS
// (default DefaultCSIAdapters). Malformed entries are an error.
func RouterFromEnv(env func(string) string) (Router, error) {
	csi := strings.TrimSpace(env(EnvCSIAdapters))
	if csi == "" {
		csi = DefaultCSIAdapters
	}
	var r Router
	var err error
	if r.CSIDrivers, err = parseRoutes(EnvCSIAdapters, csi); err != nil {
		return Router{}, err
	}
	if r.StorageClasses, err = parseRoutes(EnvSCAdapters, env(EnvSCAdapters)); err != nil {
		return Router{}, err
	}
	return r, nil
}

func parseRoutes(key, raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		k, v = strings.TrimSpace(k), strings.ToLower(strings.TrimSpace(v))
		if !ok || k == "" {
			return nil, fmt.Errorf("%s: malformed entry %q (want name=adapter)", key, item)
		}
		switch v {
		case AdapterStub, AdapterMantaFS, AdapterFlexA, AdapterGluesysMock:
		default:
			return nil, fmt.Errorf("%s: entry %q: unknown adapter %q (stub|mantafs|flexa|gluesys-mock)", key, item, v)
		}
		out[k] = v
	}
	return out, nil
}

// AdapterFor returns the adapter name owning v and the basis, or "" when no route matches
// (a platform volume: Layer A only).
func (r Router) AdapterFor(v Volume) (string, string) {
	if a, ok := r.StorageClasses[v.StorageClass]; ok && v.StorageClass != "" {
		return a, "storage-class " + v.StorageClass
	}
	if a, ok := r.CSIDrivers[v.CSIDriver]; ok && v.CSIDriver != "" {
		return a, "csi-driver " + v.CSIDriver
	}
	return "", ""
}

// ForVolume returns the adapter to ask about v. When v routes to an adapter other than the
// selected one, the routed adapter answers (not connected) — another backend's data is never
// borrowed (e.g. stub fixture data for a FlexA volume).
func ForVolume(selected Adapter, r Router, v Volume) Adapter {
	name, basis := r.AdapterFor(v)
	if name == "" || name == selected.Name() {
		return selected
	}
	reason := fmt.Sprintf("volume %s routes to %s (%s) but %s=%s", v.Key(), name, basis, EnvAdapter, selected.Name())
	switch name {
	case AdapterMantaFS:
		return &notConnected{name: name, reason: reasonMantaFS + "; " + reason}
	case AdapterFlexA:
		return &notConnected{name: name, reason: reasonFlexA + "; " + reason}
	default:
		return &notConnected{name: name, reason: reason}
	}
}
