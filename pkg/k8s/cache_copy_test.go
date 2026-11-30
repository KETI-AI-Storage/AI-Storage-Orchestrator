package k8s

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// 복사 파드: 원본은 읽기 전용(볼륨·마운트 모두), cache 는 읽기·쓰기, 웹훅 주입 끔, 토큰 없음, 번들 이미지, 워크로드 노드 required affinity.
func TestCacheCopyPodMountsSourceReadOnlyAndCacheReadWrite(t *testing.T) {
	pod, err := cacheCopyPod(types.CacheCopySpec{Namespace: "wl", SourcePVC: "trainer-input", CachePVC: "trainer-cache", SourcePath: "/dataset",
		PodName: "cache-copy-x", Node: "worker-2", JobID: "cache-x", TraceID: "tr"}, DefaultCacheCopyImage)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Labels["keti-ai-storage-injection"] != "disabled" || pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("labels %v token %v", pod.Labels, pod.Spec.AutomountServiceAccountToken)
	}
	c := pod.Spec.Containers[0]
	if c.Image != "python:3.11-slim" || c.Command[0] != "python3" || c.Command[3] != "/src/dataset" || c.Command[4] != "/cache" {
		t.Fatalf("container %v %v", c.Image, c.Command[3:])
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		vols[v.Name] = v
	}
	if s := vols["source"].PersistentVolumeClaim; s == nil || s.ClaimName != "trainer-input" || !s.ReadOnly {
		t.Fatalf("source volume %+v", vols["source"])
	}
	if s := vols["cache"].PersistentVolumeClaim; s == nil || s.ClaimName != "trainer-cache" || s.ReadOnly {
		t.Fatalf("cache volume %+v", vols["cache"])
	}
	for _, m := range c.VolumeMounts {
		if (m.Name == "source") != m.ReadOnly {
			t.Fatalf("mount %+v", m)
		}
	}
	if pod.Spec.NodeName != "" || pod.Spec.Affinity == nil ||
		pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0].Values[0] != "worker-2" {
		t.Fatalf("placement nodeName=%q affinity=%+v", pod.Spec.NodeName, pod.Spec.Affinity)
	}
	if _, err := cacheCopyPod(types.CacheCopySpec{SourcePath: "../etc"}, DefaultCacheCopyImage); err == nil {
		t.Fatal("source_path with .. accepted")
	}
	if d, _ := cacheCopySourceDir("/"); d != "/src" {
		t.Fatalf("root dir %q", d)
	}
}

// 복사 스크립트를 실제로 돌린다: 하위 디렉터리 포함 전 파일 복사, 바이트·파일 수, 양쪽 manifest 동일, verified=true.
func TestCacheCopyScriptCopiesAndVerifies(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	src, dst := t.TempDir(), t.TempDir()
	want := int64(0)
	for i, rel := range []string{"a.bin", "sub/b.bin", "sub/deeper/c.bin"} {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data := []byte(strings.Repeat(string(rune('x'+i)), 70000*(i+1)))
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		want += int64(len(data))
	}
	out, err := exec.Command(py, "-c", cacheCopyScript, src, dst).CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	r, err := parseCacheCopyResult(string(out))
	if err != nil {
		t.Fatal(err)
	}
	if r.Files != 3 || r.Bytes != want || !r.Verified || r.MismatchedFiles != 0 || r.SourceManifestSHA256 == "" || r.SourceManifestSHA256 != r.CacheManifestSHA256 {
		t.Fatalf("result %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(dst, "sub/deeper/c.bin"))
	if err != nil || len(got) != 210000 {
		t.Fatalf("copied file %d %v", len(got), err)
	}
	// 빈 원본은 오류(JSON error, 종료코드 3)
	empty := t.TempDir()
	out, err = exec.Command(py, "-c", cacheCopyScript, empty, t.TempDir()).CombinedOutput()
	if err == nil {
		t.Fatalf("empty source exited 0: %s", out)
	}
	if _, perr := parseCacheCopyResult(string(out)); perr == nil || !strings.Contains(perr.Error(), "no regular files") {
		t.Fatalf("empty source err %v (%s)", perr, out)
	}
}

func TestParseCacheCopyResult(t *testing.T) {
	r, err := parseCacheCopyResult("noise\n{\"files\":2,\"bytes\":10,\"verified\":true,\"source_manifest_sha256\":\"a\",\"cache_manifest_sha256\":\"a\"}\n")
	if err != nil || r.Files != 2 || !r.Verified {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := parseCacheCopyResult("fake logs"); err == nil {
		t.Fatal("non-JSON accepted")
	}
	if _, err := parseCacheCopyResult(`{"error":"source path not found"}`); err == nil || !strings.Contains(err.Error(), "source path not found") {
		t.Fatalf("error result %v", err)
	}
}

// claim 조회·생성·SC 확인·삭제(가짜 clientset).
func TestCacheCopierClaims(t *testing.T) {
	sc := "storage-hdd"
	kube := fake.NewSimpleClientset(
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "wl", Name: "trainer-input"},
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &sc, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-nvme"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "wl", Name: "trainer-0"}, Spec: corev1.PodSpec{NodeName: "worker-2"}},
	)
	c := CacheCopier{Kube: kube}
	ctx := context.Background()
	got, ok, err := c.GetClaim(ctx, "wl", "trainer-input")
	if err != nil || !ok || got.Phase != "Bound" || got.Size != "2Gi" || got.StorageClass != "storage-hdd" || got.AccessModes[0] != "ReadWriteOnce" {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
	if _, ok, err := c.GetClaim(ctx, "wl", "nope"); ok || err != nil {
		t.Fatalf("missing claim ok=%v err=%v", ok, err)
	}
	if ok, _ := c.StorageClassExists(ctx, "storage-nvme"); !ok {
		t.Fatal("sc not found")
	}
	if ok, err := c.StorageClassExists(ctx, "nope"); ok || err != nil {
		t.Fatalf("missing sc ok=%v err=%v", ok, err)
	}
	if n, _ := c.PodNode(ctx, "wl", "trainer-0"); n != "worker-2" {
		t.Fatalf("node %q", n)
	}
	if err := c.CreateCacheClaim(ctx, "wl", "trainer-cache", "2Gi", "storage-nvme", map[string]string{"component": "cache"}, map[string]string{"ai-storage/selected-tier": "NVME", "empty": ""}); err != nil {
		t.Fatal(err)
	}
	pvc, err := kube.CoreV1().PersistentVolumeClaims("wl").Get(ctx, "trainer-cache", metav1.GetOptions{})
	if err != nil || *pvc.Spec.StorageClassName != "storage-nvme" || pvc.Spec.Resources.Requests.Storage().String() != "2Gi" ||
		pvc.Labels["component"] != "cache" || pvc.Annotations["ai-storage/selected-tier"] != "NVME" || pvc.Annotations["empty"] != "" {
		t.Fatalf("cache claim %+v %v", pvc, err)
	}
	if err := c.DeleteClaim(ctx, "wl", "trainer-cache"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteClaim(ctx, "wl", "trainer-cache"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}

// 복사 컨테이너가 비정상 종료하면 결과를 지어내지 않고 오류(exit 코드 포함), 파드는 지운다.
func TestCacheCopierRunCopyFailedContainer(t *testing.T) {
	kube := fake.NewSimpleClientset()
	c := CacheCopier{Kube: kube, PollInterval: 10 * time.Millisecond}
	spec := types.CacheCopySpec{Namespace: "wl", SourcePVC: "s", CachePVC: "s-cache", PodName: "cache-copy-x", JobID: "cache-x", Timeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() {
		_, err := c.RunCopy(context.Background(), spec)
		done <- err
	}()
	ctx := context.Background()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p, err := kube.CoreV1().Pods("wl").Get(ctx, "cache-copy-x", metav1.GetOptions{})
		if err == nil {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "copy", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}}
			_, _ = kube.CoreV1().Pods("wl").UpdateStatus(ctx, p, metav1.UpdateOptions{})
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exit=1") {
			t.Fatalf("err %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunCopy did not return")
	}
	if _, err := kube.CoreV1().Pods("wl").Get(ctx, "cache-copy-x", metav1.GetOptions{}); err == nil {
		t.Fatal("copy pod not deleted")
	}
}

// 시간 안에 끝나지 않으면 마지막 상태와 함께 오류.
func TestCacheCopierRunCopyTimeout(t *testing.T) {
	c := CacheCopier{Kube: fake.NewSimpleClientset(), PollInterval: 10 * time.Millisecond}
	_, err := c.RunCopy(context.Background(), types.CacheCopySpec{Namespace: "wl", SourcePVC: "s", CachePVC: "c", PodName: "cache-copy-y", Timeout: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not finish within") {
		t.Fatalf("err %v", err)
	}
}
