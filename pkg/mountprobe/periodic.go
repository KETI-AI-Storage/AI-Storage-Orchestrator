package mountprobe

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"ai-storage-orchestrator/pkg/mountkey"
)

// Recorder 는 관측 1건을 허브에 기록한다(노드에 쓰지 않는다).
type Recorder func(ctx context.Context, node string, obs []mountkey.Observation) error

// Runner 는 확인 파드를 주기적으로 돌려 유휴 노드의 실증을 유지한다(기본 24h).
// 이동 직전 확인과 같은 파드·같은 규칙을 쓰고, control-plane 은 제외한다(목적지가 될 수 없다).
type Runner struct {
	cs     kubernetes.Interface
	cfg    Config
	record Recorder
	now    func() time.Time

	stop chan struct{}
	wg   sync.WaitGroup
}

// NewRunner 는 주기 실행기를 만든다.
func NewRunner(cs kubernetes.Interface, cfg Config, record Recorder) *Runner {
	return &Runner{cs: cs, cfg: cfg, record: record, now: time.Now, stop: make(chan struct{})}
}

// Start 는 즉시 한 번 돌고 그 뒤 주기마다 돈다.
func (r *Runner) Start() {
	if r == nil || !r.cfg.Enabled {
		log.Printf("[mount-probe] 주기 확인 꺼짐(MOUNT_PROBE_ENABLED=false)")
		return
	}
	log.Printf("[mount-probe] 주기 확인 시작 interval=%s namespace=%s image=%s", r.cfg.Interval, r.cfg.Namespace, r.cfg.Image)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		t := time.NewTicker(r.cfg.Interval)
		defer t.Stop()
		r.RunOnce(context.Background())
		for {
			select {
			case <-t.C:
				r.RunOnce(context.Background())
			case <-r.stop:
				return
			}
		}
	}()
}

// Stop 은 주기 실행을 멈춘다.
func (r *Runner) Stop() {
	if r == nil || !r.cfg.Enabled {
		return
	}
	close(r.stop)
	r.wg.Wait()
}

// RunOnce 는 목적지가 될 수 있는 노드마다 확인 파드를 한 번 돌려 결과를 허브에 기록한다.
func (r *Runner) RunOnce(ctx context.Context) {
	nodes, err := r.probeNodes(ctx)
	if err != nil {
		log.Printf("[mount-probe] 노드 조회 실패: %v", err)
		return
	}
	keys, why := r.probeKeys(ctx)
	if len(keys) == 0 {
		log.Printf("[mount-probe] 확인할 실증 키가 없다: %s", why)
		return
	}
	for _, node := range nodes {
		var obs []mountkey.Observation
		for _, key := range keys {
			run := fmt.Sprintf("%x", r.now().UnixNano()&0xffffffff)
			res := Probe(ctx, r.cs, r.cfg, node, key, run)
			log.Printf("[mount-probe] node=%s key=%s result=%s pvc=%s reason=%s", node, key, res.Result, res.PVC, res.Reason)
			obs = append(obs, mountkey.Observation{MountKey: key, Result: res.Result, Method: res.Method,
				Reason: res.Reason, TsUnixMs: r.now().UnixMilli()})
		}
		if r.record == nil || len(obs) == 0 {
			continue
		}
		if err := r.record(ctx, node, obs); err != nil {
			log.Printf("[mount-probe] 허브 기록 실패(node=%s): %v", node, err)
		}
	}
}

// probeNodes 는 확인할 노드다: Ready·스케줄 가능·control-plane 아님.
func (r *Runner) probeNodes(ctx context.Context) ([]string, error) {
	list, err := r.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range list.Items {
		n := &list.Items[i]
		if IsControlPlane(n) || n.Spec.Unschedulable || !isReady(n) {
			continue
		}
		out = append(out, n.Name)
	}
	return out, nil
}

// probeKeys 는 워크로드 네임스페이스의 Bound ReadWriteMany PVC 들이 쓰는 실증 키다(중복 제거, 이름순).
func (r *Runner) probeKeys(ctx context.Context) ([]string, string) {
	list, err := r.cs.CoreV1().PersistentVolumeClaims(r.cfg.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Sprintf("%s PVC 조회 실패: %v", r.cfg.Namespace, err)
	}
	seen := map[string]bool{}
	var keys []string
	for i := range list.Items {
		c := &list.Items[i]
		if c.DeletionTimestamp != nil || c.Status.Phase != corev1.ClaimBound || c.Spec.VolumeName == "" {
			continue
		}
		rwx := false
		for _, m := range c.Spec.AccessModes {
			if m == corev1.ReadWriteMany {
				rwx = true
			}
		}
		if !rwx {
			continue
		}
		key, ok := mountkey.PVKeyForVolume(ctx, r.cs, c.Spec.VolumeName)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, fmt.Sprintf("%s 에 Bound ReadWriteMany PVC 가 없다", r.cfg.Namespace)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys, ""
}

// IsControlPlane 은 control-plane 노드인지 본다(라벨 또는 NoSchedule·NoExecute taint). 정책 엔진 규칙과 같다.
func IsControlPlane(n *corev1.Node) bool {
	keys := []string{"node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master"}
	for _, k := range keys {
		if _, ok := n.Labels[k]; ok {
			return true
		}
	}
	for _, t := range n.Spec.Taints {
		for _, k := range keys {
			if t.Key == k && (t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute) {
				return true
			}
		}
	}
	return false
}

func isReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
