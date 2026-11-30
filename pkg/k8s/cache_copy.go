package k8s

// v2.13 item 7: caching operator = KETI-local cache claim copy.
//
// CacheCopier implements controller.CacheCopyRunner: it reads claims, creates the cache claim and runs one copy pod that
// mounts the source claim read-only (/src) and the cache claim read-write (/cache), copies every regular file, re-reads
// the cache side and prints one JSON result line (files, bytes, timings, manifest sha256 of both sides, mismatches).
// The image must be in the offline bundle (default python:3.11-slim). The copy pod opts out of the platform webhook
// (keti-ai-storage-injection=disabled: no sidecar, default scheduler) and mounts no service-account token.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// DefaultCacheCopyImage is in the offline image bundle (vendor/ai-storage-package/images/image-list.txt).
const DefaultCacheCopyImage = "python:3.11-slim"

const (
	cacheCopyContainer = "copy"
	cacheCopySrcMount  = "/src"
	cacheCopyDstMount  = "/cache"
	// CacheCopyVerifyMethod describes how the cache side is re-read.
	CacheCopyVerifyMethod = "cache side re-read after fsync + POSIX_FADV_DONTNEED per file; sha256 per file, manifest of (relative path, size, sha256)"
)

// cacheCopyScript copies argv[1] (source dir) into argv[2] (cache dir) and verifies by re-reading the cache side.
// Last stdout line = JSON result; exit 0 on a completed copy (verified or not), non-zero with {"error": ...} otherwise.
const cacheCopyScript = `import hashlib, json, os, sys, time
CH = 1 << 20
def emit(d):
    print(json.dumps(d, sort_keys=True)); sys.stdout.flush()
def drop(fd):
    try:
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
    except Exception:
        pass
def main():
    src, dst = os.path.normpath(sys.argv[1]), os.path.normpath(sys.argv[2])
    if not os.path.isdir(src):
        emit({"error": "source path not found or not a directory: " + src}); return 2
    files = []
    for dp, dns, fns in os.walk(src):
        dns.sort()
        for n in fns:
            p = os.path.join(dp, n)
            if os.path.isfile(p) and not os.path.islink(p):
                files.append(os.path.relpath(p, src))
    files.sort()
    if not files:
        emit({"error": "no regular files under " + src}); return 3
    man = []
    total = 0
    t0 = time.monotonic()
    for rel in files:
        s, d = os.path.join(src, rel), os.path.join(dst, rel)
        os.makedirs(os.path.dirname(d), exist_ok=True)
        h, n = hashlib.sha256(), 0
        with open(s, "rb") as fi, open(d, "wb") as fo:
            while True:
                b = fi.read(CH)
                if not b:
                    break
                h.update(b); fo.write(b); n += len(b)
            fo.flush(); os.fsync(fo.fileno()); drop(fo.fileno())
        total += n
        man.append("%s\t%d\t%s\n" % (rel, n, h.hexdigest()))
    copy_s = time.monotonic() - t0
    t1 = time.monotonic()
    cman, bad, nbad = [], [], 0
    for i, rel in enumerate(files):
        h, n = hashlib.sha256(), 0
        with open(os.path.join(dst, rel), "rb") as fi:
            drop(fi.fileno())
            while True:
                b = fi.read(CH)
                if not b:
                    break
                h.update(b); n += len(b)
        line = "%s\t%d\t%s\n" % (rel, n, h.hexdigest())
        cman.append(line)
        if line != man[i]:
            nbad += 1
            if len(bad) < 5:
                bad.append(rel)
    verify_s = time.monotonic() - t1
    ssha = hashlib.sha256("".join(man).encode()).hexdigest()
    csha = hashlib.sha256("".join(cman).encode()).hexdigest()
    emit({"files": len(files), "bytes": total, "copy_seconds": round(copy_s, 3), "verify_seconds": round(verify_s, 3),
          "throughput_bytes_per_sec": round(total / copy_s, 1) if copy_s > 0 else 0,
          "source_manifest_sha256": ssha, "cache_manifest_sha256": csha, "mismatched_files": nbad,
          "mismatch_examples": bad, "verified": nbad == 0 and ssha == csha})
    return 0
try:
    sys.exit(main())
except SystemExit:
    raise
except Exception as e:
    emit({"error": "%s: %s" % (type(e).__name__, e)}); sys.exit(4)
`

// cacheCopyScriptPaced 는 v2.13 bundle 3 item 5 대역폭 상한판이다: argv[3] = 바이트/초. 복사 루프가 1 MiB 를 쓸 때마다
// 누적 바이트가 경과 시간 × 한도를 넘으면 그만큼 잔다(평균 속도 상한; 순간 버스트는 한 청크까지). copy_seconds 는
// 잠든 시간까지 포함한 실측이다. 원본 스크립트(cacheCopyScript)는 바꾸지 않는다 — 스위치가 꺼지면 기존 명령 그대로.
var cacheCopyScriptPaced = mustReplaceOnce(mustReplaceOnce(cacheCopyScript,
	"CH = 1 << 20\n",
	"CH = 1 << 20\n"+
		"BW = int(sys.argv[3]) if len(sys.argv) > 3 else 0\n"+
		"_P = [0, None]\n"+
		"def pace(k):\n"+
		"    if BW <= 0:\n"+
		"        return\n"+
		"    if _P[1] is None:\n"+
		"        _P[1] = time.monotonic()\n"+
		"    _P[0] += k\n"+
		"    ahead = _P[0] / BW - (time.monotonic() - _P[1])\n"+
		"    if ahead > 0:\n"+
		"        time.sleep(ahead)\n"),
	"h.update(b); fo.write(b); n += len(b)\n",
	"h.update(b); fo.write(b); n += len(b); pace(len(b))\n")

func mustReplaceOnce(s, old, repl string) string {
	if strings.Count(s, old) != 1 {
		panic(fmt.Sprintf("cache copy script anchor %q not found exactly once", old))
	}
	return strings.Replace(s, old, repl, 1)
}

// CacheCopier reads/creates claims and runs the copy pod.
type CacheCopier struct {
	Kube         kubernetes.Interface
	Image        string
	PollInterval time.Duration
	// Caps 는 v2.13 bundle 3 item 5 이동 작업 상한이다(Enabled=false 면 복사 파드는 기존과 같다).
	Caps WorkCaps
}

// buildCopyPod 는 복사 파드에 상한(켜져 있을 때)을 건 파드와 그 기록이다.
func (c CacheCopier) buildCopyPod(spec types.CacheCopySpec) (*corev1.Pod, *types.WorkCapsRecord, error) {
	pod, err := cacheCopyPod(spec, c.image())
	if err != nil {
		return nil, nil, err
	}
	return pod, ApplyWorkCapsToHelperPod(pod, c.Caps), nil
}

// PlanWorkCaps 는 controller.WorkCapsPlanner 구현이다: 이 spec 의 복사 파드에 걸릴 상한 기록(꺼져 있으면 nil).
func (c CacheCopier) PlanWorkCaps(spec types.CacheCopySpec) *types.WorkCapsRecord {
	_, rec, err := c.buildCopyPod(spec)
	if err != nil {
		return nil
	}
	return rec
}

func (c CacheCopier) image() string {
	if strings.TrimSpace(c.Image) != "" {
		return strings.TrimSpace(c.Image)
	}
	return DefaultCacheCopyImage
}

func (c CacheCopier) poll() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return 2 * time.Second
}

func (c CacheCopier) kube() (kubernetes.Interface, error) {
	if c.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	return c.Kube, nil
}

// GetClaim returns the live claim (exists=false when NotFound).
func (c CacheCopier) GetClaim(ctx context.Context, namespace, name string) (*types.CacheSourceClaim, bool, error) {
	k, err := c.kube()
	if err != nil {
		return nil, false, err
	}
	pvc, err := k.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := &types.CacheSourceClaim{Namespace: namespace, Name: name, Phase: string(pvc.Status.Phase)}
	if pvc.Spec.StorageClassName != nil {
		out.StorageClass = *pvc.Spec.StorageClassName
	}
	if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		out.Size = q.String()
	}
	for _, m := range pvc.Spec.AccessModes {
		out.AccessModes = append(out.AccessModes, string(m))
	}
	return out, true, nil
}

// StorageClassExists reports whether the StorageClass exists.
func (c CacheCopier) StorageClassExists(ctx context.Context, name string) (bool, error) {
	k, err := c.kube()
	if err != nil {
		return false, err
	}
	_, err = k.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// PodNode returns the node the pod is bound to.
func (c CacheCopier) PodNode(ctx context.Context, namespace, pod string) (string, error) {
	k, err := c.kube()
	if err != nil {
		return "", err
	}
	p, err := k.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return p.Spec.NodeName, nil
}

// CreateCacheClaim creates the (new, empty) cache claim, ReadWriteOnce.
func (c CacheCopier) CreateCacheClaim(ctx context.Context, namespace, name, size, storageClass string, labels, annotations map[string]string) error {
	k, err := c.kube()
	if err != nil {
		return err
	}
	q, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("size %q: %w", size, err)
	}
	lb := map[string]string{"app": "ai-storage-orchestrator"}
	for kk, v := range labels {
		if v != "" {
			lb[kk] = v
		}
	}
	an := map[string]string{}
	for kk, v := range annotations {
		if v != "" {
			an[kk] = v
		}
	}
	sc := storageClass
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: lb, Annotations: an},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &sc,
			Resources:        corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: q}},
		},
	}
	_, err = k.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, pvc, metav1.CreateOptions{})
	return err
}

// DeleteClaim deletes a claim (NotFound is not an error).
func (c CacheCopier) DeleteClaim(ctx context.Context, namespace, name string) error {
	k, err := c.kube()
	if err != nil {
		return err
	}
	err = k.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// cacheCopySourceDir is the directory inside the copy pod to copy (the source claim mounted at /src, plus source_path).
func cacheCopySourceDir(sourcePath string) (string, error) {
	p := path.Clean("/" + strings.TrimSpace(sourcePath))
	for _, part := range strings.Split(sourcePath, "/") {
		if part == ".." {
			return "", fmt.Errorf("source_path %q must not contain ..", sourcePath)
		}
	}
	if p == "/" {
		return cacheCopySrcMount, nil
	}
	return cacheCopySrcMount + p, nil
}

// cacheCopyPod builds the copy pod.
func cacheCopyPod(spec types.CacheCopySpec, image string) (*corev1.Pod, error) {
	srcDir, err := cacheCopySourceDir(spec.SourcePath)
	if err != nil {
		return nil, err
	}
	no := false
	ann := map[string]string{"ai-storage.keti/cache-source": spec.Namespace + "/" + spec.SourcePVC, "ai-storage.keti/cache-claim": spec.Namespace + "/" + spec.CachePVC}
	if t := strings.TrimSpace(spec.TraceID); t != "" {
		ann["keti.apollo/trace-id"] = t
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: spec.PodName, Namespace: spec.Namespace,
			Labels: map[string]string{
				"app": "ai-storage-orchestrator", "component": "cache-copy", "ai-storage.orchestrator/cacheID": spec.JobID,
				// the platform webhook skips this pod (no sidecar that would keep it Running, default scheduler)
				"keti-ai-storage-injection": "disabled",
			},
			Annotations: ann,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  &no,
			TerminationGracePeriodSeconds: func() *int64 { v := int64(5); return &v }(),
			Containers: []corev1.Container{{
				Name: cacheCopyContainer, Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
				Command: []string{"python3", "-c", cacheCopyScript, srcDir, cacheCopyDstMount},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")}},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "source", MountPath: cacheCopySrcMount, ReadOnly: true},
					{Name: "cache", MountPath: cacheCopyDstMount},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "source", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.SourcePVC, ReadOnly: true}}},
				{Name: "cache", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: spec.CachePVC}}},
			},
		},
	}
	if n := strings.TrimSpace(spec.Node); n != "" {
		// required affinity (not spec.nodeName): the scheduler still runs, so a WaitForFirstConsumer cache claim binds.
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{n}}}}}}}}
	}
	return pod, nil
}

// parseCacheCopyResult reads the last JSON line of the copy pod log.
func parseCacheCopyResult(logs string) (*types.CacheCopyResult, error) {
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var r types.CacheCopyResult
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			return nil, fmt.Errorf("copy result is not JSON: %v", err)
		}
		if r.Error != "" {
			return &r, fmt.Errorf("copy pod reported: %s", r.Error)
		}
		return &r, nil
	}
	return nil, fmt.Errorf("copy pod printed no JSON result")
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// RunCopy creates the copy pod, waits for its copy container to terminate, parses the result and deletes the pod.
func (c CacheCopier) RunCopy(ctx context.Context, spec types.CacheCopySpec) (*types.CacheCopyResult, error) {
	k, err := c.kube()
	if err != nil {
		return nil, err
	}
	pod, caps, err := c.buildCopyPod(spec)
	if err != nil {
		return nil, err
	}
	id := spec.Namespace + "/" + spec.PodName
	if caps != nil {
		log.Print(CapsLogLine("cache", spec.JobID, id, caps))
	}
	start := time.Now()
	if _, err := k.CoreV1().Pods(spec.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create copy pod %s: %w", id, err)
	}
	defer func() {
		_ = k.CoreV1().Pods(spec.Namespace).Delete(context.Background(), spec.PodName, metav1.DeleteOptions{})
	}()
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for {
		cur, err := k.CoreV1().Pods(spec.Namespace).Get(wctx, spec.PodName, metav1.GetOptions{})
		if err == nil {
			var term *corev1.ContainerStateTerminated
			for _, cs := range cur.Status.ContainerStatuses {
				if cs.Name == cacheCopyContainer && cs.State.Terminated != nil {
					term = cs.State.Terminated
				}
			}
			if term != nil {
				raw, lerr := k.CoreV1().Pods(spec.Namespace).GetLogs(spec.PodName, &corev1.PodLogOptions{Container: cacheCopyContainer}).Do(wctx).Raw()
				logs := string(raw)
				res, perr := parseCacheCopyResult(logs)
				if res != nil {
					res.Image, res.Node, res.VerifyMethod = c.image(), cur.Spec.NodeName, CacheCopyVerifyMethod
					res.PodSeconds = time.Since(start).Seconds()
				}
				switch {
				case perr != nil && lerr != nil:
					return res, fmt.Errorf("copy pod %s terminated exit=%d reason=%s; logs unreadable: %v", id, term.ExitCode, term.Reason, lerr)
				case perr != nil:
					return res, fmt.Errorf("copy pod %s terminated exit=%d reason=%s: %v (log tail: %s)", id, term.ExitCode, term.Reason, perr, tail(logs, 200))
				case term.ExitCode != 0:
					return res, fmt.Errorf("copy pod %s terminated exit=%d reason=%s", id, term.ExitCode, term.Reason)
				}
				return res, nil
			}
			last = string(cur.Status.Phase)
			for _, cond := range cur.Status.Conditions {
				if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse && cond.Message != "" {
					last += " (" + cond.Reason + ": " + tail(cond.Message, 160) + ")"
				}
			}
		} else if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("copy pod %s disappeared before its result was read", id)
		}
		select {
		case <-wctx.Done():
			return nil, fmt.Errorf("copy pod %s did not finish within %s (last state: %s)", id, timeout, orUnknownState(last))
		case <-time.After(c.poll()):
		}
	}
}

func orUnknownState(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
