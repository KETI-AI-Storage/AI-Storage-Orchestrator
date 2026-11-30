package reservation

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Defaults (configurable through Manager fields / orchestrator env).
const (
	DefaultTTL       = 10 * time.Minute
	DefaultRetention = time.Hour
)

// ErrNoCapacity means no candidate node (planned node, then same-rack nodes) can hold the reservation.
var ErrNoCapacity = errors.New("no node can hold the reservation")

// PrepareRequest describes the capacity a migration wants to hold.
type PrepareRequest struct {
	TraceID     string
	Namespace   string
	Workload    string
	MigrationID string
	PlannedNode string
	SourceNode  string
	Resources   Resources
	// TTL overrides Manager.TTL when longer (a reservation must outlive the migration attempt).
	TTL time.Duration
}

// Manager runs PREPARE/COMMIT/RELEASE/EXPIRE against a Store. One orchestrator replica serialises
// prepares with mu, so two migrations cannot both pass the fit check for the same free capacity.
type Manager struct {
	Store     Store
	Client    kubernetes.Interface
	TTL       time.Duration
	Retention time.Duration
	RackLabel string
	Now       func() time.Time
	mu        sync.Mutex
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) ttl() time.Duration {
	if m.TTL > 0 {
		return m.TTL
	}
	return DefaultTTL
}

func (m *Manager) retention() time.Duration {
	if m.Retention > 0 {
		return m.Retention
	}
	return DefaultRetention
}

// RackLabelKey is the node label used for the same-rack fallback.
func (m *Manager) RackLabelKey() string {
	if strings.TrimSpace(m.RackLabel) != "" {
		return strings.TrimSpace(m.RackLabel)
	}
	return DefaultRackLabel
}

func logTrace(trace, format string, args ...interface{}) {
	log.Printf("trace_id=%s [2PC] "+format, append([]interface{}{trace}, args...)...)
}

func fmtRes(r Resources) string {
	return fmt.Sprintf("cpu_m=%d mem_bytes=%d gpu=%d", r.CPUMilli, r.MemoryBytes, r.GPU)
}

type candidate struct {
	node      string
	placement string
}

// Prepare holds req.Resources on the planned node, or (if it does not fit) on another node of the
// same rack. Other workloads' active reservations are subtracted from free capacity; the same
// workload's own reservations are not. A still-active reservation of the same migration is reused.
func (m *Manager) Prepare(ctx context.Context, req PrepareRequest) (*Reservation, error) {
	if m == nil || m.Store == nil || m.Client == nil {
		return nil, fmt.Errorf("reservation manager is not configured")
	}
	if strings.TrimSpace(req.PlannedNode) == "" || strings.TrimSpace(req.Namespace) == "" {
		return nil, fmt.Errorf("reservation prepare: planned node and namespace are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	key := WorkloadKey(req.Namespace, req.TraceID, req.Workload)
	existing, err := m.Store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list reservations: %w", err)
	}
	if req.MigrationID != "" {
		for _, r := range existing {
			if r.MigrationID == req.MigrationID && r.Active(now) {
				logTrace(req.TraceID, "prepare reused id=%s node=%s migration=%s", r.ID, r.Node, r.MigrationID)
				return r, nil
			}
		}
	}
	cands, order, rackNote := m.candidates(ctx, req)
	logTrace(req.TraceID, "prepare candidates order=%s%s", order, rackNote)
	var reasons []string
	for _, c := range cands {
		free, detail, err := m.free(ctx, c.node, key, now, existing)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: %v", c.node, err))
			continue
		}
		if why := shortfall(req.Resources, free, detail); why != "" {
			reasons = append(reasons, c.node+": "+why)
			continue
		}
		ttl := m.ttl()
		if req.TTL > ttl {
			ttl = req.TTL
		}
		reason := "fits on planned node"
		if c.placement == PlacementSameRack {
			reason = "planned node full (" + strings.Join(reasons, "; ") + "); same-rack fallback"
		}
		r := &Reservation{
			APIVersion: APIVersion, ID: "rsv-" + uuid.New().String()[:8], Namespace: req.Namespace, Workload: req.Workload,
			WorkloadKey: key, TraceID: req.TraceID, MigrationID: req.MigrationID, Node: c.node, PlannedNode: req.PlannedNode,
			SourceNode: req.SourceNode, Placement: c.placement, Resources: req.Resources, State: StatePrepared,
			CreatedAt: now, ExpiresAt: now.Add(ttl), UpdatedAt: now, Reason: reason,
			History: []Transition{{State: StatePrepared, At: now, Reason: reason}},
		}
		if err := m.Store.Create(ctx, r); err != nil {
			return nil, fmt.Errorf("store reservation: %w", err)
		}
		logTrace(req.TraceID, "prepare id=%s node=%s placement=%s planned=%s workload=%s migration=%s %s ttl=%s expires_at=%s free_before=%s reason=%q",
			r.ID, r.Node, r.Placement, req.PlannedNode, key, req.MigrationID, fmtRes(req.Resources), ttl, r.ExpiresAt.Format(time.RFC3339), fmtRes(free), reason)
		return r, nil
	}
	msg := strings.Join(reasons, "; ")
	logTrace(req.TraceID, "prepare refused workload=%s planned=%s %s reasons=%q", key, req.PlannedNode, fmtRes(req.Resources), msg)
	return nil, fmt.Errorf("%w: %s", ErrNoCapacity, msg)
}

// candidates returns the planned node first, then the other ready nodes of the same rack (by name).
func (m *Manager) candidates(ctx context.Context, req PrepareRequest) ([]candidate, string, string) {
	cands := []candidate{{node: req.PlannedNode, placement: PlacementSameNode}}
	order := req.PlannedNode + "(" + PlacementSameNode + ")"
	key := m.RackLabelKey()
	planned, err := m.Client.CoreV1().Nodes().Get(ctx, req.PlannedNode, metav1.GetOptions{})
	if err != nil {
		return cands, order, fmt.Sprintf(" (no same-rack fallback: planned node %s unreadable: %v)", req.PlannedNode, err)
	}
	rack := planned.Labels[key]
	if rack == "" {
		return cands, order, fmt.Sprintf(" (no same-rack fallback: planned node %s has no %s label)", req.PlannedNode, key)
	}
	nodes, err := m.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: key + "=" + rack})
	if err != nil {
		return cands, order, fmt.Sprintf(" (no same-rack fallback: list %s=%s nodes: %v)", key, rack, err)
	}
	var names []string
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if n.Name == req.PlannedNode || n.Name == req.SourceNode || n.Labels[key] != rack {
			continue
		}
		names = append(names, n.Name)
	}
	sort.Strings(names)
	for _, n := range names {
		cands = append(cands, candidate{node: n, placement: PlacementSameRack})
		order += fmt.Sprintf(",%s(%s %s=%s)", n, PlacementSameRack, key, rack)
	}
	if len(names) == 0 {
		return cands, order, fmt.Sprintf(" (no other node in %s=%s)", key, rack)
	}
	return cands, order, ""
}

// Free returns the node's free capacity for workloadKey: allocatable minus non-terminal pod
// requests minus other workloads' active reservations whose owner pod is not on the node yet.
func (m *Manager) Free(ctx context.Context, node, workloadKey string, now time.Time) (Resources, string, error) {
	existing, err := m.Store.List(ctx)
	if err != nil {
		return Resources{}, "", err
	}
	return m.free(ctx, node, workloadKey, now, existing)
}

func (m *Manager) free(ctx context.Context, node, workloadKey string, now time.Time, existing []*Reservation) (Resources, string, error) {
	n, err := m.Client.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return Resources{}, "", fmt.Errorf("get node: %w", err)
	}
	if n.Spec.Unschedulable {
		return Resources{}, "", fmt.Errorf("node is cordoned (unschedulable)")
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue {
			return Resources{}, "", fmt.Errorf("node is not Ready")
		}
	}
	alloc := Resources{CPUMilli: n.Status.Allocatable.Cpu().MilliValue(), MemoryBytes: n.Status.Allocatable.Memory().Value()}
	if q, ok := n.Status.Allocatable[GPUResource]; ok {
		alloc.GPU = q.Value()
	}
	pods, err := m.Client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return Resources{}, "", fmt.Errorf("list pods: %w", err)
	}
	var used Resources
	owners := map[string]bool{}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != node || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		used = used.add(ResourcesFromPodSpec(&p.Spec, nil))
		if id := p.Labels[PodLabel]; id != "" {
			owners[id] = true
		}
	}
	var held Resources
	for _, r := range existing {
		if r.Node != node || !r.Active(now) || r.WorkloadKey == workloadKey || owners[r.ID] {
			continue
		}
		held = held.add(r.Resources)
	}
	free := alloc.sub(used).sub(held)
	detail := fmt.Sprintf("allocatable %s, pods %s, other reservations %s", fmtRes(alloc), fmtRes(used), fmtRes(held))
	return free, detail, nil
}

func shortfall(need, free Resources, detail string) string {
	var parts []string
	if need.CPUMilli > free.CPUMilli {
		parts = append(parts, fmt.Sprintf("cpu need %dm free %dm", need.CPUMilli, free.CPUMilli))
	}
	if need.MemoryBytes > free.MemoryBytes {
		parts = append(parts, fmt.Sprintf("memory need %d free %d", need.MemoryBytes, free.MemoryBytes))
	}
	if need.GPU > free.GPU {
		parts = append(parts, fmt.Sprintf("gpu need %d free %d", need.GPU, free.GPU))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ") + " (" + detail + ")"
}

// Commit marks an active reservation committed (the moved workload runs on the node).
func (m *Manager) Commit(ctx context.Context, id, reason string) (*Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.Store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	now := m.now()
	if !r.Active(now) {
		state := r.State
		if !r.Terminal() && !now.Before(r.ExpiresAt) {
			state = StateExpired
		}
		return nil, fmt.Errorf("reservation %s cannot be committed: state=%s", id, state)
	}
	r.State, r.UpdatedAt, r.Reason = StateCommitted, now, reason
	r.ExpiresAt = now.Add(m.ttl())
	r.History = append(r.History, Transition{State: StateCommitted, At: now, Reason: reason})
	if err := m.Store.Update(ctx, r); err != nil {
		return nil, err
	}
	logTrace(r.TraceID, "commit id=%s node=%s migration=%s %s expires_at=%s reason=%q", r.ID, r.Node, r.MigrationID, fmtRes(r.Resources), r.ExpiresAt.Format(time.RFC3339), reason)
	return r, nil
}

// Release ends a reservation (move complete, failure, timeout, rollback). Releasing a terminal
// record is a no-op so every failure path may call it.
func (m *Manager) Release(ctx context.Context, id, reason string) (*Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := m.Store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Terminal() {
		return r, nil
	}
	now := m.now()
	r.State, r.UpdatedAt, r.Reason = StateReleased, now, reason
	r.History = append(r.History, Transition{State: StateReleased, At: now, Reason: reason})
	if err := m.Store.Update(ctx, r); err != nil {
		return nil, err
	}
	logTrace(r.TraceID, "release id=%s node=%s migration=%s reason=%q", r.ID, r.Node, r.MigrationID, reason)
	return r, nil
}

// List returns every stored reservation.
func (m *Manager) List(ctx context.Context) ([]*Reservation, error) {
	return m.Store.List(ctx)
}

// GC marks reservations past expires_at as expired and deletes terminal records older than the
// retention. Expired reservations are already ignored by Active() before GC runs.
// 스케줄러 단계 예약(OwnedByScheduler)은 건너뛴다: 그 수명은 스케줄러 GC가 맡고, 두 소유자가 같은
// 기록을 경쟁해서 고치지 않게 한다. 빈 용량 계산(free)에서는 계속 다른 워크로드 예약으로 센다.
func (m *Manager) GC(ctx context.Context) (expired, deleted int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all, err := m.Store.List(ctx)
	if err != nil {
		return 0, 0, err
	}
	now := m.now()
	for _, r := range all {
		if r.OwnedByScheduler() {
			continue
		}
		switch {
		case !r.Terminal() && !now.Before(r.ExpiresAt):
			reason := fmt.Sprintf("TTL elapsed at %s", r.ExpiresAt.Format(time.RFC3339))
			r.State, r.UpdatedAt, r.Reason = StateExpired, now, reason
			r.History = append(r.History, Transition{State: StateExpired, At: now, Reason: reason})
			if uerr := m.Store.Update(ctx, r); uerr != nil {
				err = uerr
				continue
			}
			expired++
			logTrace(r.TraceID, "expire id=%s node=%s migration=%s reason=%q", r.ID, r.Node, r.MigrationID, reason)
		case r.Terminal() && now.Sub(r.UpdatedAt) > m.retention():
			if derr := m.Store.Delete(ctx, r.ID); derr != nil {
				err = derr
				continue
			}
			deleted++
		}
	}
	return expired, deleted, err
}

// Run calls GC every interval until ctx ends.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, _, err := m.GC(ctx); err != nil {
				log.Printf("[2PC] reservation GC: %v", err)
			}
		}
	}
}
