package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// plannedCopier 는 WorkCapsPlanner 를 구현한 가짜 복사기다(pkg/k8s.CacheCopier 와 같은 기록 계산).
type plannedCopier struct {
	*fakeCacheCopier
	caps k8s.WorkCaps
}

func (p plannedCopier) PlanWorkCaps(spec types.CacheCopySpec) *types.WorkCapsRecord {
	return k8s.CacheCopier{Caps: p.caps}.PlanWorkCaps(spec)
}

func onCaps() k8s.WorkCaps {
	return k8s.LoadWorkCaps(func(k string) string {
		return map[string]string{k8s.MigrationWorkCapsSwitch: "true", k8s.MigrationWorkCPULimit: "500m",
			k8s.MigrationWorkMemoryLimit: "128Mi", k8s.MigrationWorkBandwidthMbps: "200"}[k]
	})
}

// caching: 켜져 있으면 CacheDetails.work_caps 에 복사 파드 이름·상한·층별 적용 여부가 남고, 꺼져 있으면 필드 자체가 없다.
func TestCachingRecordsWorkCapsOfCopyPod(t *testing.T) {
	for _, on := range []bool{false, true} {
		caps := k8s.WorkCaps{}
		if on {
			caps = onCaps()
		}
		f := newFakeCopier()
		cc := NewCachingController(nil, nil)
		cc.SetCacheCopier(plannedCopier{f, caps}, map[string]string{"NVME": "storage-nvme"}, time.Minute)
		resp, err := cc.CreateCache(copyRequest())
		if err != nil {
			t.Fatal(err)
		}
		r := waitCacheTerminal(t, cc, resp.CacheID)
		raw, _ := json.Marshal(r.Details)
		if !on {
			if r.Details.WorkCaps != nil || strings.Contains(string(raw), "work_caps") {
				t.Fatalf("caps off recorded work_caps: %s", raw)
			}
			continue
		}
		w := r.Details.WorkCaps
		if w == nil || w.CPULimit != "500m" || w.MemoryLimit != "128Mi" || w.BandwidthMbps != 200 ||
			!reflect.DeepEqual(w.AppliedTo, []string{r.Details.CopyPod}) ||
			!strings.HasPrefix(w.BandwidthLayers["tool"], "applied(copy script pacing 25000000 bytes/s)") ||
			!strings.HasPrefix(w.BandwidthLayers["cni_annotation"], "applied(") {
			t.Fatalf("work_caps %+v", w)
		}
		if !strings.Contains(string(raw), `"work_caps":{"enabled":true,"cpu_limit":"500m","memory_limit":"128Mi","bandwidth_mbps":200,"applied_to":["wl/cache-copy-`) {
			t.Fatalf("json %s", raw)
		}
	}
}

func capsBareEnv(t *testing.T) (*fake.Clientset, *corev1.Pod) {
	t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "ws", UID: "bare-uid", Annotations: map[string]string{"a": "b"}},
		Spec: corev1.PodSpec{NodeName: "w1", Containers: []corev1.Container{{Name: "c", Image: "x", Command: []string{"train"},
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	cs := fake.NewSimpleClientset(kNode("w1", "8"), kNode("w2", "8"), pod)
	cs.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if p, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod); ok && p.Labels["migration.ai-storage/job"] == "true" {
			p.Status.Phase = corev1.PodSucceeded
		}
		return false, nil, nil
	})
	return cs, pod
}

func runCapsMigration(t *testing.T, caps *k8s.WorkCaps) (*types.MigrationResponse, *corev1.Pod, *corev1.Pod, string) {
	t.Helper()
	buf := captureControllerLog(t)
	cs, orig := capsBareEnv(t)
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	mc.postMetricWait = 0
	if caps != nil {
		mc.SetWorkCaps(*caps)
	}
	resp, err := mc.StartMigration(&types.MigrationRequest{PodName: "bare", PodNamespace: "ws", TargetNode: "w2", Stage: stageOutput, Timeout: 30})
	if err != nil {
		t.Fatal(err)
	}
	final := waitTerminal(t, mc, resp.MigrationID, 5*time.Second)
	if final.Status != types.MigrationStatusCompleted {
		t.Fatalf("status=%s %s", final.Status, final.Message)
	}
	moved, err := cs.CoreV1().Pods("ws").Get(context.Background(), final.Details.NewPodName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return final, orig, moved, buf.String()
}

// migration: 상한을 켜도 이동된 워크로드(사용자 컨테이너) 스펙은 꺼졌을 때와 같다(golden) — 자원·명령·애노테이션 불변,
// CNI 대역폭 애노테이션 없음. 기록은 applied_to 비어 있음 + 사유 + 층별 unavailable(사유).
func TestMigrationWorkCapsNeverTouchUserWorkload(t *testing.T) {
	offResp, orig, offPod, offLog := runCapsMigration(t, nil)
	caps := onCaps()
	onResp, _, onPod, onLog := runCapsMigration(t, &caps)

	if offResp.Details.WorkCaps != nil || strings.Contains(offLog, "[CAPS]") {
		t.Fatalf("caps off recorded/logged caps: %+v", offResp.Details.WorkCaps)
	}
	offSpec, _ := json.Marshal(offPod.Spec)
	onSpec, _ := json.Marshal(onPod.Spec)
	if string(offSpec) != string(onSpec) {
		t.Fatalf("moved pod spec differs with caps on:\noff %s\non  %s", offSpec, onSpec)
	}
	strip := func(m map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range m {
			if k != "migration.ai-storage/id" { // 실행마다 다른 migration id
				out[k] = v
			}
		}
		return out
	}
	if !reflect.DeepEqual(strip(offPod.Annotations), strip(onPod.Annotations)) {
		t.Fatalf("annotations differ: off=%v on=%v", offPod.Annotations, onPod.Annotations)
	}
	if _, ok := onPod.Annotations[k8s.CNIEgressBandwidthAnnotation]; ok {
		t.Fatal("bandwidth annotation set on the moved user workload")
	}
	if !reflect.DeepEqual(onPod.Spec.Containers[0].Resources, orig.Spec.Containers[0].Resources) {
		t.Fatalf("user resources changed: %+v", onPod.Spec.Containers[0].Resources)
	}

	w := onResp.Details.WorkCaps
	if w == nil || !w.Enabled || w.CPULimit != "500m" || w.BandwidthMbps != 200 || w.AppliedTo == nil || len(w.AppliedTo) != 0 ||
		!strings.HasPrefix(w.BandwidthLayers["tool"], "unavailable(no orchestrator copy step") ||
		!strings.HasPrefix(w.BandwidthLayers["cni_annotation"], "unavailable(") ||
		len(w.Notes) == 0 || !strings.Contains(w.Notes[len(w.Notes)-1], "user's own containers") {
		t.Fatalf("migration work_caps %+v", w)
	}
	if !strings.Contains(onLog, "[CAPS] migration="+onResp.MigrationID+" pod=- cpu=500m mem=128Mi bw=200Mbps layers=cni_annotation=unavailable(") {
		t.Fatalf("missing [CAPS] line:\n%s", onLog)
	}
}

// 서비스형 보호: Deployment(ReplicaSet) 소유 파드는 상한을 켜도 옮기지 않는다(가용 복제본이 줄지 않음) — 기존 거부 그대로.
func TestMigrationWorkCapsKeepServiceRejection(t *testing.T) {
	ctrl := true
	owned := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "ws",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5c8d", Controller: &ctrl}}},
		Spec: corev1.PodSpec{NodeName: "w1", Containers: []corev1.Container{{Name: "app", Image: "x"}}}}
	cs := fake.NewSimpleClientset(owned)
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	mc.SetWorkCaps(onCaps())
	resp, err := mc.StartMigration(&types.MigrationRequest{PodName: "web-1", PodNamespace: "ws", SourceNode: "w1", TargetNode: "w2"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != types.MigrationStatusRejected || !strings.Contains(resp.Message, "ControllerManagedPodUnsupported") {
		t.Fatalf("resp %+v", resp)
	}
	pods, _ := cs.CoreV1().Pods("ws").List(context.Background(), metav1.ListOptions{})
	if len(pods.Items) != 1 {
		t.Fatalf("pods=%d, want only the original", len(pods.Items))
	}
}

// cloneMigrationDetails 는 work_caps 를 깊은 복사한다(읽기 경로가 실행 중 기록과 경합하지 않게).
func TestCloneMigrationDetailsDeepCopiesWorkCaps(t *testing.T) {
	d := &types.MigrationDetails{WorkCaps: &types.WorkCapsRecord{AppliedTo: []string{"a"}, BandwidthLayers: map[string]string{"tool": "x"}, Notes: []string{"n"}}}
	c := cloneMigrationDetails(d)
	c.WorkCaps.AppliedTo[0], c.WorkCaps.BandwidthLayers["tool"], c.WorkCaps.Notes[0] = "b", "y", "m"
	if d.WorkCaps.AppliedTo[0] != "a" || d.WorkCaps.BandwidthLayers["tool"] != "x" || d.WorkCaps.Notes[0] != "n" {
		t.Fatalf("clone shares work_caps: %+v", d.WorkCaps)
	}
}
