package nodestoragestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/storagebackend"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// 환경 변수.
const (
	EnvEnabled  = "NODE_STORAGE_STATE_ENABLED"  // 기본 false: 노드 조회·CR 쓰기 없음
	EnvInterval = "NODE_STORAGE_STATE_INTERVAL" // 기본 60s
)

// DefaultInterval은 노드 상태 갱신 주기 기본값이다.
const DefaultInterval = 60 * time.Second

// FieldManager는 server-side apply 필드 관리자 이름이다.
const FieldManager = "ai-storage-orchestrator-node-storage-state"

// Enabled는 스위치가 true/1/yes/on 일 때만 켜짐이다.
func Enabled(env func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(env(EnvEnabled))) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}

// Interval은 갱신 주기다(비우면 60s, 0 이하·형식 오류는 오류).
func Interval(env func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(env(EnvInterval))
	if raw == "" {
		return DefaultInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", EnvInterval, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s=%q: must be > 0", EnvInterval, raw)
	}
	return d, nil
}

// Applier는 CR 하나를 쓴다.
type Applier interface {
	Apply(ctx context.Context, obj NodeStorageState) error
}

// Writer는 노드마다 어댑터에 묻고 CR 을 쓴다.
type Writer struct {
	Adapter  storagebackend.Adapter
	Nodes    func(ctx context.Context) ([]string, error)
	Applier  Applier
	Interval time.Duration
	// QueryTimeout은 노드 한 개 조회 제한이다(0 이면 Interval, Interval 도 0 이면 제한 없음).
	QueryTimeout time.Duration
	Now          func() time.Time
	Logf         func(format string, args ...interface{})
	// last는 이번 프로세스에서 실측을 쓴 노드다. 다음 조회가 실패하면 그 CR 을 덮어쓰지 않는다.
	last map[string]struct{}
}

func (w *Writer) kept(node string) bool {
	_, ok := w.last[node]
	return ok
}

func (w *Writer) logf(format string, args ...interface{}) {
	if w.Logf != nil {
		w.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// SyncOnce는 모든 노드를 한 번 갱신하고 쓴 CR 수를 돌려준다. 어댑터의 "연결 안 됨"은 오류가 아니라
// status(source=none, quality=missing, reason)로 기록한다. CR 쓰기 실패만 오류로 모은다.
func (w *Writer) SyncOnce(ctx context.Context) (int, error) {
	names, err := w.Nodes(ctx)
	if err != nil {
		return 0, fmt.Errorf("list nodes: %w", err)
	}
	timeout := w.QueryTimeout
	if timeout <= 0 {
		timeout = w.Interval
	}
	written := 0
	var errs []error
	for _, node := range names {
		qctx, cancel := ctx, context.CancelFunc(func() {})
		if timeout > 0 {
			qctx, cancel = context.WithTimeout(ctx, timeout)
		}
		ns, qerr := w.Adapter.QueryNodeStorage(qctx, node)
		cancel()
		ns.Node = node
		if errors.Is(qerr, storagebackend.ErrPushOnly) {
			// push 는 이 루프가 값을 만들지 않는다. 핸들러가 쓴 CR 을 유지한다.
			continue
		}
		if qerr != nil && w.kept(node) {
			// 직전 실측이 있다. 실패한 조회로 그 값을 지우지 않는다.
			w.logf("node %s: query failed, keeping last measured value: %v", node, qerr)
			continue
		}
		if qerr != nil && !errors.Is(qerr, storagebackend.ErrNotConnected) {
			// 어댑터 오류: 값은 쓰지 않고 missing + 사유만 남긴다.
			ns = storagebackend.NodeStorage{Node: node, Source: storagebackend.SourceNone, Reason: "adapter query failed: " + qerr.Error(),
				Quality: storagebackend.NodeQuality{StorageNodeID: storagebackend.QualityMissing, RackID: storagebackend.QualityMissing}}
		}
		if ns.ObservedAt.IsZero() && !ns.IsMeasured() && w.Now != nil {
			ns.ObservedAt = w.Now()
		}
		obj := NodeStorageState{
			TypeMeta:   metav1.TypeMeta{APIVersion: APIVersion, Kind: Kind},
			ObjectMeta: metav1.ObjectMeta{Name: node},
			Spec:       NodeStorageStateSpec{NodeName: node},
			Status:     StatusFrom(w.Adapter.Name(), ns),
		}
		if err := w.Applier.Apply(ctx, obj); err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", node, err))
			continue
		}
		if ns.IsMeasured() {
			if w.last == nil {
				w.last = map[string]struct{}{}
			}
			w.last[node] = struct{}{}
		}
		written++
		if ns.Source == storagebackend.SourceMock {
			// gluesys-mock(KETI 가정 API 모의 서버, 개발·nightly 전용) 답: source=mock·quality=mock 으로 쓴다(실측 아님).
			// 스케줄러는 SCHEDULER_ALLOW_MOCK_STORAGE=true 일 때만 이 값을 쓴다. nightly 는 이 줄로 "mock → CR" 을 확인한다.
			w.logf("[NODE-STORAGE] node=%s provider=%s source=mock measured=false written=true tiers=%d storage_node_id=%q rack_id=%q reason=%q",
				node, obj.Status.Provider, len(ns.Tiers), ns.StorageNodeID, ns.RackID, "KETI-assumed gluesys-mock API values (not measured)")
			continue
		}
		w.logf("[NODE-STORAGE] node=%s provider=%s source=%s measured=%t reason=%q", node, obj.Status.Provider, obj.Status.Source, ns.IsMeasured(), ns.Reason)
	}
	return written, errors.Join(errs...)
}

// Run은 ctx 가 끝날 때까지 Interval 마다 SyncOnce 를 돈다(시작 직후 1회).
func (w *Writer) Run(ctx context.Context) {
	interval := w.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if n, err := w.SyncOnce(ctx); err != nil {
			w.logf("[NODE-STORAGE] sync wrote %d CRs, errors: %v", n, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// DynamicApplier는 dynamic client 로 spec 을 apply 한 뒤 status 서브리소스를 apply 한다
// (status 서브리소스 apply 는 객체가 없으면 만들지 못하므로 두 번 나눈다).
type DynamicApplier struct {
	Client dynamic.Interface
}

func (d DynamicApplier) Apply(ctx context.Context, obj NodeStorageState) error {
	opts := metav1.ApplyOptions{FieldManager: FieldManager, Force: true}
	specObj := map[string]interface{}{
		"apiVersion": APIVersion, "kind": Kind,
		"metadata": map[string]interface{}{"name": obj.Name},
		"spec":     map[string]interface{}{"nodeName": obj.Spec.NodeName},
	}
	if _, err := d.Client.Resource(GVR).Apply(ctx, obj.Name, &unstructured.Unstructured{Object: specObj}, opts); err != nil {
		return fmt.Errorf("apply spec: %w", err)
	}
	raw, err := json.Marshal(obj.Status)
	if err != nil {
		return err
	}
	var status map[string]interface{}
	if err := json.Unmarshal(raw, &status); err != nil {
		return err
	}
	statusObj := map[string]interface{}{
		"apiVersion": APIVersion, "kind": Kind,
		"metadata": map[string]interface{}{"name": obj.Name},
		"status":   status,
	}
	if _, err := d.Client.Resource(GVR).ApplyStatus(ctx, obj.Name, &unstructured.Unstructured{Object: statusObj}, opts); err != nil {
		return fmt.Errorf("apply status: %w", err)
	}
	return nil
}

// NodeNames는 클러스터 노드 이름 목록 함수다.
func NodeNames(kube kubernetes.Interface) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		l, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(l.Items))
		for _, n := range l.Items {
			out = append(out, n.Name)
		}
		return out, nil
	}
}

// StartFromEnv는 스위치가 켜졌을 때만 writer 를 goroutine 으로 띄운다. 꺼져 있으면 아무것도 만들지 않는다.
func StartFromEnv(ctx context.Context, env func(string) string, adapter storagebackend.Adapter, kube kubernetes.Interface, dyn dynamic.Interface, logger *log.Logger) (bool, error) {
	logf := log.Printf
	if logger != nil {
		logf = logger.Printf
	}
	if !Enabled(env) {
		logf("[NODE-STORAGE] node storage state writer disabled (%s not true)", EnvEnabled)
		return false, nil
	}
	interval, err := Interval(env)
	if err != nil {
		return false, err
	}
	if adapter == nil || kube == nil || dyn == nil {
		return false, errors.New("node storage state writer needs an adapter, a kube client and a dynamic client")
	}
	w := &Writer{Adapter: adapter, Nodes: NodeNames(kube), Applier: DynamicApplier{Client: dyn}, Interval: interval, Now: time.Now, Logf: logf}
	logf("[NODE-STORAGE] node storage state writer enabled: adapter=%s interval=%s (CR %s)", adapter.Name(), interval, GVR.String())
	go w.Run(ctx)
	return true, nil
}
