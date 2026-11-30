// Package storagebackend is the single storage backend adapter interface for Layer B
// (data-plane cooperation with a partner storage backend: volume tier read, volume I/O
// telemetry, cache/prefetch/tier hints).
//
// Status (v2.13): NO adapter is connected to a real backend.
//
//   - Layer A (Kubernetes-native: StorageClass / PVC / labels) works without any backend and
//     does not use this package. For partner StorageClasses (e.g. the FlexA CSI driver
//     csi.flexa.com, class flexa-sc-lustre) the Layer A answer is the admission webhook's
//     external StorageClass tier mapping AI_STORAGE_EXTERNAL_SC_TIERS (v2.13 B.5): it records
//     an operator-declared tier on the PVC and never rewrites storageClassName. That tier is
//     a declared configuration value, not a backend observation.
//   - Layer B goes through Adapter. The Router maps a volume's CSI driver / StorageClass to
//     the adapter that would own it (csi.flexa.com -> flexa); the selected adapter comes from
//     STORAGE_BACKEND_ADAPTER=none|stub|mantafs|flexa (default none).
//
// Adapters:
//
//   - none:    nothing configured; every call returns ErrNotConnected.
//   - stub:    serves fixture data from a file (STORAGE_BACKEND_STUB_FIXTURE); every result is
//     labelled Source="stub". For tests/demos only. Stub data is never measured data.
//   - mantafs: not connected. No API spec / proto was received from the partner; the gRPC
//     transport is a KETI assumption. An endpoint (MANTAFS_ENDPOINT) may be configured but no
//     request is sent because no request/response format is agreed.
//   - flexa:   not connected. FlexA is installed as a CSI driver only; no data-plane API
//     (tier / I/O / hint) is known.
//   - gluesys-mock (v2.13, test only): talks to the KETI mock server (cmd/gluesys-mock-server,
//     GLUESYS_MOCK_ENDPOINT) that implements a KETI ASSUMPTION of the Gluesys API (assumed-api v0,
//     pkg/storagebackend/gluesysmock) pending Gluesys confirmation. Every value is Source="mock",
//     field quality "mock", hint status "mock"; responses without the X-KETI-Mock header are refused
//     (ErrNotMockServer), so a real Gluesys endpoint is never read or written. Mock is never measured
//     unless a caller explicitly passes MeasuredPolicy{AllowMock:true} (test-only switch
//     STORAGE_BACKEND_MOCK_AS_MEASURED=true with adapter gluesys-mock). The NodeStorageState writer does
//     not write mock answers to the CR (log line only). The name "gluesys" stays reserved (unknown).
//
// Honesty rule for callers: only Source=SourceBackend (a future real adapter) counts as
// measured (IsMeasured). TierAvailability / IOAvailability / TierReading turn stub and
// not-connected results into availability=unavailable with a reason (e.g. "backend adapter
// is a stub"), so stub/fixture values can never become a measured tier-fit or I/O value.
// Hints are recorded with an honest status: sent | not_connected | stub | error.
//
// Node-local storage state (v2.13 bundle 3 item 8): QueryNodeStorage(ctx, node) returns per-tier
// capacity/free/IOPS/throughput/cache/queue/latency plus storage node and rack ids, each with a
// quality (measured|estimated|missing). No adapter measures anything yet: stub answers source=stub
// with every quality missing and the reason "Gluesys API 미수령"; none/mantafs/flexa answer
// source=none, missing, ErrNotConnected. pkg/nodestoragestate writes the answer into the
// NodeStorageState CR (NODE_STORAGE_STATE_ENABLED, default off) for the scheduler cache.
package storagebackend
