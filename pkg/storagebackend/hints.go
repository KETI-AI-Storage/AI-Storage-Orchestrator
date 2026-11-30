package storagebackend

import (
	"context"
	"log"
	"sync"

	"ai-storage-orchestrator/pkg/gluesys"
)

// Recorder keeps the most recent hint results and per-status counts (in memory).
type Recorder struct {
	mu     sync.Mutex
	max    int
	recent []HintResult
	counts map[string]int
}

// NewRecorder keeps up to max recent results (max<=0 → 100).
func NewRecorder(max int) *Recorder {
	if max <= 0 {
		max = 100
	}
	return &Recorder{max: max, counts: map[string]int{}}
}

// Add records one result.
func (r *Recorder) Add(res HintResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counts[res.Status]++
	r.recent = append(r.recent, res)
	if len(r.recent) > r.max {
		r.recent = append([]HintResult(nil), r.recent[len(r.recent)-r.max:]...)
	}
}

// Recent returns a copy of the recent results (oldest first).
func (r *Recorder) Recent() []HintResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]HintResult(nil), r.recent...)
}

// Counts returns a copy of the per-status counts.
func (r *Recorder) Counts() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int, len(r.counts))
	for k, v := range r.counts {
		out[k] = v
	}
	return out
}

// HintBridge implements gluesys.Integration (the hint interface the migration / provisioning /
// caching controllers already call) by routing every call through an Adapter and recording the
// honest status. not_connected and stub are expected outcomes and return nil (the controllers
// treat hints as best-effort); only status=error returns the error.
type HintBridge struct {
	adapter  Adapter
	recorder *Recorder
	logger   *log.Logger
}

// NewHintBridge wraps a (logger nil → log.Default()).
func NewHintBridge(a Adapter, logger *log.Logger) *HintBridge {
	if logger == nil {
		logger = log.Default()
	}
	return &HintBridge{adapter: a, recorder: NewRecorder(0), logger: logger}
}

// Recorder returns the hint result recorder.
func (b *HintBridge) Recorder() *Recorder { return b.recorder }

// Adapter returns the wrapped adapter.
func (b *HintBridge) Adapter() Adapter { return b.adapter }

func (b *HintBridge) send(ctx context.Context, req HintRequest) error {
	res, err := b.adapter.Hint(ctx, req)
	if res.Adapter == "" {
		res.Adapter = b.adapter.Name()
	}
	if res.Kind == "" {
		res.Kind = req.Kind
	}
	if res.Dataset == "" {
		res.Dataset = req.Dataset
	}
	if res.Status == "" { // an adapter that forgot the status: classify honestly, never as sent
		res.Status = StatusError
		if err == nil {
			res.Reason = "adapter returned no status"
		}
	}
	if err != nil && res.Status == StatusSent {
		res.Status = StatusError
	}
	if err != nil && res.Reason == "" {
		res.Reason = err.Error()
	}
	b.recorder.Add(res)
	b.logger.Printf("[storage-backend] hint=%s adapter=%s status=%s dataset=%q ns=%q pvc=%q reason=%q",
		res.Kind, res.Adapter, res.Status, req.Dataset, req.Namespace, req.PVC, res.Reason)
	if res.Status == StatusError {
		return err
	}
	return nil
}

func fromDatasetContext(kind string, d gluesys.DatasetContext) HintRequest {
	return HintRequest{Kind: kind, Workload: d.WorkloadName, Dataset: d.DatasetName, Namespace: d.Namespace,
		Node: d.NodeName, PVC: d.PVCName, PV: d.PVName}
}

func (b *HintBridge) PrepareDataset(ctx context.Context, d gluesys.DatasetContext) error {
	return b.send(ctx, fromDatasetContext(HintPrepareDataset, d))
}

func (b *HintBridge) ReleaseDatasetHint(ctx context.Context, d gluesys.DatasetContext) error {
	return b.send(ctx, fromDatasetContext(HintReleaseDataset, d))
}

func (b *HintBridge) ReportPodPlacement(ctx context.Context, d gluesys.DatasetContext) error {
	return b.send(ctx, fromDatasetContext(HintReportPlacement, d))
}

func (b *HintBridge) ReportDatasetUsage(ctx context.Context, d gluesys.DatasetContext, u gluesys.DatasetUsage) error {
	req := fromDatasetContext(HintReportUsage, d)
	req.BytesRead, req.BytesWritten, req.AccessPattern, req.Note = u.TotalBytesRead, u.TotalBytesWritten, u.AccessPattern, u.Note
	return b.send(ctx, req)
}

// NewHintBridgeFromEnv selects the adapter (STORAGE_BACKEND_ADAPTER, default none) and wraps it.
func NewHintBridgeFromEnv(env func(string) string, logger *log.Logger) (*HintBridge, error) {
	a, err := Select(env)
	if err != nil {
		return nil, err
	}
	return NewHintBridge(a, logger), nil
}
