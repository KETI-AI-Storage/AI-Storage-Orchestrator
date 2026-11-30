package k8s

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func capsEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

var capsValues = map[string]string{
	MigrationWorkCPULimit:      "500m",
	MigrationWorkMemoryLimit:   "32Mi",
	MigrationWorkBandwidthMbps: "100",
}

func capsSpec() types.CacheCopySpec {
	return types.CacheCopySpec{Namespace: "wl", SourcePVC: "in", CachePVC: "cache", SourcePath: "/d", PodName: "cache-copy-x", Node: "w2", JobID: "cache-x", TraceID: "tr"}
}

// 스위치 꺼짐: 값이 설정돼 있어도 복사 파드는 기존 cacheCopyPod 와 바이트 단위로 같고 기록은 없다(golden).
func TestWorkCapsOffCopyPodIsByteIdentical(t *testing.T) {
	want, err := cacheCopyPod(capsSpec(), DefaultCacheCopyImage)
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []map[string]string{{}, capsValues, {MigrationWorkCapsSwitch: "false", MigrationWorkCPULimit: "1"}} {
		caps := LoadWorkCaps(capsEnv(env))
		if caps.Enabled {
			t.Fatalf("enabled without switch: %+v", caps)
		}
		got, rec, err := CacheCopier{Caps: caps}.buildCopyPod(capsSpec())
		if err != nil {
			t.Fatal(err)
		}
		wb, _ := json.Marshal(want)
		gb, _ := json.Marshal(got)
		if string(wb) != string(gb) || !reflect.DeepEqual(want, got) {
			t.Fatalf("caps off changed the copy pod:\nwant %s\ngot  %s", wb, gb)
		}
		if rec != nil || (CacheCopier{Caps: caps}).PlanWorkCaps(capsSpec()) != nil {
			t.Fatalf("caps off produced a record %+v", rec)
		}
	}
}

// 스위치 켜짐: 복사 보조 컨테이너에 limit=설정값, request=min(limit, 기존 request); 대역폭은 스크립트 pacing + CNI 애노테이션.
func TestWorkCapsOnCapsCopyHelper(t *testing.T) {
	env := map[string]string{MigrationWorkCapsSwitch: "true"}
	for k, v := range capsValues {
		env[k] = v
	}
	caps := LoadWorkCaps(capsEnv(env))
	pod, rec, err := CacheCopier{Caps: caps}.buildCopyPod(capsSpec())
	if err != nil {
		t.Fatal(err)
	}
	c := pod.Spec.Containers[0]
	q := func(l corev1.ResourceList, n corev1.ResourceName) string { v := l[n]; return v.String() }
	if q(c.Resources.Limits, corev1.ResourceCPU) != "500m" || q(c.Resources.Requests, corev1.ResourceCPU) != "100m" {
		t.Fatalf("cpu limit/request = %s/%s, want 500m/100m (request kept: below limit)", q(c.Resources.Limits, corev1.ResourceCPU), q(c.Resources.Requests, corev1.ResourceCPU))
	}
	if q(c.Resources.Limits, corev1.ResourceMemory) != "32Mi" || q(c.Resources.Requests, corev1.ResourceMemory) != "32Mi" {
		t.Fatalf("memory limit/request = %s/%s, want 32Mi/32Mi (request lowered to the limit)", q(c.Resources.Limits, corev1.ResourceMemory), q(c.Resources.Requests, corev1.ResourceMemory))
	}
	if c.Command[2] != cacheCopyScriptPaced || c.Command[len(c.Command)-1] != "12500000" || c.Command[3] != "/src/d" || c.Command[4] != "/cache" {
		t.Fatalf("command not paced at 12500000 B/s: %q", c.Command[3:])
	}
	if pod.Annotations[CNIEgressBandwidthAnnotation] != "100M" || pod.Annotations[CNIIngressBandwidthAnnotation] != "100M" {
		t.Fatalf("CNI annotations %v", pod.Annotations)
	}
	if rec == nil || !rec.Enabled || rec.CPULimit != "500m" || rec.MemoryLimit != "32Mi" || rec.BandwidthMbps != 100 ||
		!reflect.DeepEqual(rec.AppliedTo, []string{"wl/cache-copy-x"}) {
		t.Fatalf("record %+v", rec)
	}
	if !strings.HasPrefix(rec.BandwidthLayers[BandwidthLayerTool], "applied(copy script pacing 12500000 bytes/s)") ||
		!strings.HasPrefix(rec.BandwidthLayers[BandwidthLayerCNI], "applied(") ||
		!strings.Contains(rec.BandwidthLayers[BandwidthLayerCNI], "bandwidth plugin") {
		t.Fatalf("layers %v", rec.BandwidthLayers)
	}
	line := CapsLogLine("cache", "cache-x", "wl/cache-copy-x", rec)
	for _, want := range []string{"[CAPS] cache=cache-x pod=wl/cache-copy-x cpu=500m mem=32Mi bw=100Mbps layers=cni_annotation=applied(", "tool=applied(copy script pacing"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line %q missing %q", line, want)
		}
	}
	// PlanWorkCaps 는 RunCopy 가 만드는 파드와 같은 기록이다.
	if !reflect.DeepEqual((CacheCopier{Caps: caps}).PlanWorkCaps(capsSpec()), rec) {
		t.Fatal("PlanWorkCaps differs from the pod build")
	}
}

// 켜졌지만 CPU 만 설정: 메모리·대역폭은 건드리지 않고 사유를 기록한다.
func TestWorkCapsOnCPUOnly(t *testing.T) {
	caps := LoadWorkCaps(capsEnv(map[string]string{MigrationWorkCapsSwitch: "TRUE", MigrationWorkCPULimit: "50m"}))
	base, _ := cacheCopyPod(capsSpec(), DefaultCacheCopyImage)
	pod, rec, _ := CacheCopier{Caps: caps}.buildCopyPod(capsSpec())
	c := pod.Spec.Containers[0]
	if v := c.Resources.Requests[corev1.ResourceCPU]; v.String() != "50m" {
		t.Fatalf("cpu request %s, want 50m (min(limit, 100m))", v.String())
	}
	if _, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		t.Fatal("memory limit set without MIGRATION_WORK_MEMORY_LIMIT")
	}
	if !reflect.DeepEqual(c.Command, base.Spec.Containers[0].Command) || !reflect.DeepEqual(pod.Annotations, base.Annotations) {
		t.Fatal("command/annotations changed without a bandwidth limit")
	}
	if rec.BandwidthLayers[BandwidthLayerTool] != "unavailable(no bandwidth limit configured)" || len(rec.AppliedTo) != 1 {
		t.Fatalf("record %+v", rec)
	}
}

// 잘못된 값은 지어낸 값으로 바꾸지 않고 무시 + 사유.
func TestLoadWorkCapsIgnoresInvalidValues(t *testing.T) {
	caps := LoadWorkCaps(capsEnv(map[string]string{MigrationWorkCapsSwitch: "true", MigrationWorkCPULimit: "lots", MigrationWorkMemoryLimit: "-1Mi", MigrationWorkBandwidthMbps: "1.5"}))
	if caps.CPULimit != "" || caps.MemoryLimit != "" || caps.BandwidthMbps != 0 || len(caps.Notes) != 3 {
		t.Fatalf("caps %+v", caps)
	}
	pod, rec, _ := CacheCopier{Caps: caps}.buildCopyPod(capsSpec())
	base, _ := cacheCopyPod(capsSpec(), DefaultCacheCopyImage)
	if !reflect.DeepEqual(pod, base) || len(rec.AppliedTo) != 0 || len(rec.Notes) != 3 {
		t.Fatalf("invalid values must not cap anything: rec=%+v", rec)
	}
}

// 도구가 속도 제한을 지원하면(rsync) 그 옵션을, 없으면(cp, tar) unavailable(사유) — 명령은 그대로.
func TestRateLimitCopyCommandRsyncPresentVsAbsent(t *testing.T) {
	out, layer := RateLimitCopyCommand([]string{"/usr/bin/rsync", "-a", "/src/", "/cache/"}, 8)
	if !reflect.DeepEqual(out, []string{"/usr/bin/rsync", "--bwlimit=976", "-a", "/src/", "/cache/"}) || layer != "applied(rsync --bwlimit=976 KiB/s)" {
		t.Fatalf("rsync: %q %q", out, layer)
	}
	for _, cmd := range [][]string{{"cp", "-a", "/src/.", "/cache/"}, {"sh", "-c", "tar cf - . | tar xf - -C /cache"}} {
		out, layer := RateLimitCopyCommand(cmd, 8)
		if !reflect.DeepEqual(out, cmd) || !strings.HasPrefix(layer, "unavailable(") {
			t.Fatalf("%v: %q %q", cmd, out, layer)
		}
	}
	// 다른 python3 스크립트는 pacing 판이 없다.
	if _, layer := RateLimitCopyCommand([]string{"python3", "-c", "print(1)"}, 8); !strings.HasPrefix(layer, "unavailable(") {
		t.Fatalf("foreign python script: %q", layer)
	}
}

// pacing 스크립트를 실제로 돌린다: 1 Mbit/s(125000 B/s)로 250000 바이트 → copy_seconds ≥ 약 2초, 검증은 그대로 verified.
func TestCacheCopyScriptPacedThrottles(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	src, dst := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.bin"), make([]byte, 125000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "b.bin"), make([]byte, 125000), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, _ := RateLimitCopyCommand([]string{"python3", "-c", cacheCopyScript, src, dst}, 1)
	out, err := exec.Command(py, cmd[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	res, err := parseCacheCopyResult(string(out))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Verified || res.Bytes != 250000 || res.CopySeconds < 1.8 {
		t.Fatalf("paced copy: verified=%v bytes=%d copy_seconds=%.3f (want >= ~2s at 125000 B/s)", res.Verified, res.Bytes, res.CopySeconds)
	}
}

// 사용자 워크로드(이동된 파드) 스펙 빌더는 상한과 무관하다: 컨테이너 자원이 원본 그대로.
func TestOptimizedPodKeepsUserResources(t *testing.T) {
	orig := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}}}}}}
	orig.Name, orig.Namespace = "p", "ns"
	got := buildOptimizedPodSpec(orig, "w2", []types.ContainerState{{Name: "c", ShouldMigrate: true}}, "ckpt", "")
	if !reflect.DeepEqual(got.Spec.Containers[0].Resources, orig.Spec.Containers[0].Resources) {
		t.Fatalf("user resources changed: %+v", got.Spec.Containers[0].Resources)
	}
}
