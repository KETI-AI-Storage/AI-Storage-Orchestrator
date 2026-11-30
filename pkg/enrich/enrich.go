// Package enrich는 P1 스냅샷 인제스트 시 Kubernetes API로 연결 정보와 클러스터 지표를 보강한다.
// pvc_uid·volume_id(PV UID 대체)·concurrent_job_count·kueue_wait_seconds·stage_transfer_bytes를 채운다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package enrich

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var workloadGVR = schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}

// TierResolver는 PVC의 현재 티어를 판정한다(섹션 2 provider). nil이면 티어 필드를 채우지 않는다.
type TierResolver interface {
	ResolvePVC(ctx context.Context, namespace, pvc string) (tier, pool, source, reason string, err error)
}

// Enricher는 인제스트 보강기다.
type Enricher struct {
	Client  kubernetes.Interface
	Dynamic dynamic.Interface
	Tier    TierResolver
	// History는 같은 trace의 저장 스냅샷 목록이다(단계 간 전송 계산).
	History func(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
}

func f64(v float64) *float64 { return &v }

func measured(v float64, source, scope string) *types.MetricSample {
	return &types.MetricSample{Value: f64(v), Availability: "available", Quality: "measured", Source: source, Scope: scope}
}

func unavailable(source, scope, reason string) *types.MetricSample {
	return &types.MetricSample{Availability: "unavailable", Quality: "missing", Source: source, Scope: scope, Reason: reason}
}

func splitPod(ref string) (string, string) {
	ns, name, ok := strings.Cut(ref, "/")
	if !ok {
		return "", ref
	}
	return ns, name
}

// Enrich는 snap을 제자리에서 보강한다. 각 항목은 독립적으로 실패하며 실패 사유를 남긴다.
func (e *Enricher) Enrich(ctx context.Context, snap *types.StorageSnapshotV1) {
	if e == nil || snap == nil || e.Client == nil {
		return
	}
	ns, name := splitPod(snap.Pod)
	if snap.Connection != nil && snap.Connection.Namespace != "" {
		ns = snap.Connection.Namespace
	}
	e.enrichVolumes(ctx, ns, snap)
	pod, podErr := e.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if podErr != nil {
		pod = nil
	}
	e.enrichConcurrency(ctx, snap, pod, podErr)
	e.enrichKueue(ctx, snap, pod, podErr)
	e.enrichStageTransfer(ctx, snap)
}

func (e *Enricher) enrichVolumes(ctx context.Context, ns string, snap *types.StorageSnapshotV1) {
	if snap.Connection == nil {
		return
	}
	for i := range snap.Connection.Volumes {
		v := &snap.Connection.Volumes[i]
		pvc, err := e.Client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, v.PVC, metav1.GetOptions{})
		if err != nil {
			v.VolumeID = &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "PersistentVolumeClaim", Reason: "PVC 조회 실패: " + err.Error()}
			continue
		}
		v.PVCUID = string(pvc.UID)
		if pvc.Spec.VolumeName == "" {
			v.VolumeID = &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "PersistentVolumeClaim.spec.volumeName", Reason: "PVC가 아직 PV에 바인딩되지 않음"}
		} else if pv, err := e.Client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{}); err == nil {
			v.VolumeID = &types.TextSample{Value: string(pv.UID), Availability: "partial", Quality: "proxy",
				Source: "PersistentVolume.metadata.uid (MantaFS volume_id 대체)", Reason: "MantaFS 볼륨 식별자 부재로 PersistentVolume UID로 대체"}
		} else {
			v.VolumeID = &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "PersistentVolume", Reason: "PV 조회 실패: " + err.Error()}
		}
		if e.Tier != nil {
			tier, pool, source, reason, err := e.Tier.ResolvePVC(ctx, ns, v.PVC)
			if err != nil {
				v.TierReason = "티어 판정 실패: " + err.Error()
			} else {
				v.StorageTier, v.Pool, v.TierSource, v.TierReason = tier, pool, source, reason
			}
		}
	}
}

func claimsOf(p *corev1.Pod) map[string]bool {
	out := map[string]bool{}
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			out[p.Namespace+"/"+v.PersistentVolumeClaim.ClaimName] = true
		}
	}
	return out
}

// workloadKey는 파드를 Job/Workflow 등 소유 워크로드 단위로 묶는 키다.
func workloadKey(p *corev1.Pod) string {
	for _, o := range p.OwnerReferences {
		return o.Kind + "/" + string(o.UID)
	}
	return "Pod/" + string(p.UID)
}

func (e *Enricher) enrichConcurrency(ctx context.Context, snap *types.StorageSnapshotV1, self *corev1.Pod, selfErr error) {
	src := "Kubernetes API: 같은 노드에서 PVC를 마운트한 Running 파드의 소유 워크로드 수(자기 워크로드 제외)"
	if self == nil {
		snap.Metrics.ConcurrentJobCount = unavailable(src, "node", fmt.Sprintf("관측 대상 파드 조회 실패: %v", selfErr))
		return
	}
	node := self.Spec.NodeName
	if node == "" {
		node = snap.Node
	}
	pods, err := e.Client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		snap.Metrics.ConcurrentJobCount = unavailable(src, "node", "파드 목록 조회 실패: "+err.Error())
		return
	}
	selfKey := workloadKey(self)
	nodeSet := map[string]bool{}
	volSet := map[string]map[string]bool{}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != node || p.Status.Phase != corev1.PodRunning || p.UID == self.UID {
			continue
		}
		key := workloadKey(p)
		if key == selfKey {
			continue
		}
		cl := claimsOf(p)
		if len(cl) == 0 {
			continue
		}
		nodeSet[key] = true
		for c := range cl {
			if volSet[c] == nil {
				volSet[c] = map[string]bool{}
			}
			volSet[c][key] = true
		}
	}
	snap.Metrics.ConcurrentJobCount = measured(float64(len(nodeSet)), src, "node")
	for i := range snap.Volumes {
		v := &snap.Volumes[i]
		if v.Metrics == nil {
			v.Metrics = map[string]types.MetricSample{}
		}
		v.Metrics["concurrent_job_count"] = *measured(float64(len(volSet[self.Namespace+"/"+v.PVC])), "Kubernetes API: 같은 PVC를 마운트한 Running 파드의 소유 워크로드 수(자기 워크로드 제외)", "volume")
	}
}

func (e *Enricher) enrichKueue(ctx context.Context, snap *types.StorageSnapshotV1, pod *corev1.Pod, podErr error) {
	src := "Kueue Workload: QuotaReserved 시각 - 생성 시각"
	if pod == nil {
		snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", fmt.Sprintf("관측 대상 파드 조회 실패: %v", podErr))
		return
	}
	jobUID := ""
	for _, o := range pod.OwnerReferences {
		if o.Kind == "Job" {
			jobUID = string(o.UID)
		}
	}
	if jobUID == "" {
		snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", "Kueue 관리 대상 Job 소유 파드가 아님(Argo 단계 파드 등)")
		return
	}
	if e.Dynamic == nil {
		snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", "동적 클라이언트 미구성")
		return
	}
	list, err := e.Dynamic.Resource(workloadGVR).Namespace(pod.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		reason := "Kueue Workload 조회 실패: " + err.Error()
		if apierrors.IsNotFound(err) {
			reason = "Kueue 미설치로 Workload 리소스 없음"
		}
		snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", reason)
		return
	}
	for _, wl := range list.Items {
		if !ownedBy(&wl, jobUID) {
			continue
		}
		created := wl.GetCreationTimestamp().Time
		if at, ok := conditionTrueAt(&wl, "QuotaReserved"); ok {
			snap.Metrics.KueueWaitSeconds = measured(at.Sub(created).Seconds(), src, "pod")
		} else {
			snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", "Workload가 아직 QuotaReserved 되지 않음(대기 중)")
		}
		return
	}
	snap.Metrics.KueueWaitSeconds = unavailable(src, "pod", "Job에 대응하는 Kueue Workload 없음(Kueue 미관리 Job)")
}

func ownedBy(u *unstructured.Unstructured, uid string) bool {
	for _, o := range u.GetOwnerReferences() {
		if string(o.UID) == uid {
			return true
		}
	}
	return false
}

func conditionTrueAt(u *unstructured.Unstructured, condType string) (time.Time, bool) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m["type"] != condType || m["status"] != "True" {
			continue
		}
		s, _ := m["lastTransitionTime"].(string)
		t, err := time.Parse(time.RFC3339, s)
		return t, err == nil
	}
	return time.Time{}, false
}

func volValue(v types.VolumeMetrics, key string) (float64, bool) {
	s, ok := v.Metrics[key]
	if !ok || s.Availability != "available" || s.Value == nil {
		return 0, false
	}
	return *s.Value, true
}

// enrichStageTransfer는 이전 단계가 쓴 PVC에서 이번 단계가 읽은 VFS 바이트를 합산한다.
// 산출물 파일과 복사 동작을 식별하지 못하므로 규격의 재전송량 대신 proxy로 표시한다.
func (e *Enricher) enrichStageTransfer(ctx context.Context, snap *types.StorageSnapshotV1) {
	src := "같은 workflow 이전 단계가 쓴 PVC의 다음 단계 볼륨별 VFS 읽기 바이트"
	stage := ""
	if snap.Connection != nil {
		stage = snap.Connection.StageID
	}
	if e.History == nil || snap.TraceID == "" || stage == "" {
		snap.Metrics.StageTransferBytes = unavailable(src, "workflow", "trace_id 또는 stage_id가 없어 단계 이력과 연결 불가")
		return
	}
	hist, err := e.History(ctx, snap.TraceID)
	if err != nil {
		snap.Metrics.StageTransferBytes = unavailable(src, "workflow", "스냅샷 이력 조회 실패: "+err.Error())
		return
	}
	sort.Slice(hist, func(i, j int) bool { return hist[i].CollectedAt.Before(hist[j].CollectedAt) })
	written := map[string]string{} // pvc -> 쓴 이전 단계
	for _, h := range hist {
		if h == nil || h.SnapshotID == snap.SnapshotID || h.Connection == nil || h.Connection.StageID == stage || !h.CollectedAt.Before(snap.CollectedAt) {
			continue
		}
		for _, v := range h.Volumes {
			if w, ok := volValue(v, "app_write_bytes"); ok && w > 0 {
				written[v.PVC] = h.Connection.StageID + "@" + h.Node
			}
		}
	}
	if len(written) == 0 {
		snap.Metrics.StageTransferBytes = unavailable(src, "workflow", "같은 workflow의 이전 단계 쓰기 관측 기록 없음(첫 단계이거나 이전 단계 미관측)")
		return
	}
	total, readable := 0.0, false
	var from []string
	for _, v := range snap.Volumes {
		prev, ok := written[v.PVC]
		if !ok {
			continue
		}
		if r, ok := volValue(v, "app_read_bytes"); ok {
			total += r
			readable = true
			from = append(from, v.PVC+"<-"+prev)
		}
	}
	if !readable {
		snap.Metrics.StageTransferBytes = unavailable(src, "workflow", "이전 단계 출력 PVC의 볼륨별 읽기 바이트 미가용")
		return
	}
	sort.Strings(from)
	snap.Metrics.StageTransferBytes = &types.MetricSample{Value: f64(total), Availability: "partial", Quality: "proxy", Source: src + " [" + strings.Join(from, ",") + "]", Scope: "workflow", Reason: "읽은 파일이 이전 단계 산출물인지, 다른 노드로 재전송됐는지 확인할 경로·전송 이력 없음"}
}
