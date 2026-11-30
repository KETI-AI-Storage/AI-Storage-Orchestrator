package k8s

// v2.13 bundle 3 item 5: 공통 보호 — 이동 작업의 CPU·대역폭 상한.
//
// 대상은 오케스트레이터가 "데이터를 옮기려고" 직접 만드는 보조(helper) 컨테이너뿐이다. 사용자 워크로드 컨테이너의
// requests/limits 는 절대 바꾸지 않는다.
//   - caching 복사 파드(cache-copy-*, python3 복사 스크립트): CPU·메모리 상한 + 대역폭 상한(스크립트 자체 pacing) +
//     CNI bandwidth 애노테이션.
//   - migration 단계 파드(decode/filter/output)·이동된 Kueue Job: 원본 파드의 사용자 컨테이너를 그대로 옮긴 것이다
//     (보조 컨테이너가 아니다) → 상한을 걸지 않고 기록에 사유를 남긴다. 체크포인트 데이터는 워크로드가 직접 PVC 에 쓴다
//     (오케스트레이터의 복사 단계가 없다).
//
// 스위치 MIGRATION_WORK_CAPS_ENABLED(기본 false)가 CPU·대역폭 상한을 함께 연다. 꺼져 있으면 만들어지는 파드는 바이트 단위로
// 기존과 같다. 값이 비어 있으면 그 상한은 걸지 않는다(지어내지 않는다).

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	MigrationWorkCapsSwitch       = "MIGRATION_WORK_CAPS_ENABLED"
	MigrationWorkCPULimit         = "MIGRATION_WORK_CPU_LIMIT"
	MigrationWorkMemoryLimit      = "MIGRATION_WORK_MEMORY_LIMIT"
	MigrationWorkBandwidthMbps    = "MIGRATION_WORK_BANDWIDTH_MBPS"
	CNIEgressBandwidthAnnotation  = "kubernetes.io/egress-bandwidth"
	CNIIngressBandwidthAnnotation = "kubernetes.io/ingress-bandwidth"

	// bandwidth_layers 키
	BandwidthLayerTool = "tool"
	BandwidthLayerCNI  = "cni_annotation"
)

// cniAnnotationScope 는 CNI 애노테이션이 무엇을 제한하는지(그리고 무엇을 못 하는지)다 — 효과를 부풀리지 않는다.
const cniAnnotationScope = "applied(annotation set; enforced only if the CNI chain has the bandwidth plugin, not checked by the orchestrator; " +
	"it limits the pod network interface only — I/O of mounted claims goes through the node, not the pod interface)"

// WorkCaps 는 이동 작업 보조 컨테이너 상한 설정이다(env 에서 읽음).
type WorkCaps struct {
	Enabled       bool
	CPULimit      string // 빈 값 = CPU 상한 없음
	MemoryLimit   string // 빈 값 = 메모리 상한 없음
	BandwidthMbps int64  // 0 = 대역폭 상한 없음
	// Notes 는 잘못된 값을 무시한 사유다(지어낸 기본값으로 바꾸지 않는다).
	Notes []string
}

// LoadWorkCaps 는 env 를 읽는다. 스위치가 꺼져 있으면 값이 있어도 Enabled=false 이고 아무것도 걸지 않는다.
func LoadWorkCaps(getenv func(string) string) WorkCaps {
	c := WorkCaps{Enabled: strings.EqualFold(strings.TrimSpace(getenv(MigrationWorkCapsSwitch)), "true")}
	if v := strings.TrimSpace(getenv(MigrationWorkCPULimit)); v != "" {
		if q, err := resource.ParseQuantity(v); err != nil || q.Sign() <= 0 {
			c.Notes = append(c.Notes, fmt.Sprintf("%s=%q ignored (not a positive quantity)", MigrationWorkCPULimit, v))
		} else {
			c.CPULimit = v
		}
	}
	if v := strings.TrimSpace(getenv(MigrationWorkMemoryLimit)); v != "" {
		if q, err := resource.ParseQuantity(v); err != nil || q.Sign() <= 0 {
			c.Notes = append(c.Notes, fmt.Sprintf("%s=%q ignored (not a positive quantity)", MigrationWorkMemoryLimit, v))
		} else {
			c.MemoryLimit = v
		}
	}
	if v := strings.TrimSpace(getenv(MigrationWorkBandwidthMbps)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
			c.Notes = append(c.Notes, fmt.Sprintf("%s=%q ignored (not a positive integer Mbit/s)", MigrationWorkBandwidthMbps, v))
		} else {
			c.BandwidthMbps = n
		}
	}
	return c
}

// Record 는 결과에 남길 기본 기록이다(applied_to·layers 는 호출부가 채운다). 꺼져 있으면 nil.
func (c WorkCaps) Record() *types.WorkCapsRecord {
	if !c.Enabled {
		return nil
	}
	return &types.WorkCapsRecord{Enabled: true, CPULimit: c.CPULimit, MemoryLimit: c.MemoryLimit, BandwidthMbps: c.BandwidthMbps,
		AppliedTo: []string{}, BandwidthLayers: map[string]string{}, Notes: append([]string(nil), c.Notes...)}
}

// capResources 는 보조 컨테이너 자원에 상한을 건다: limit=설정값, request=min(limit, 기존 request).
func capResources(r *corev1.ResourceRequirements, name corev1.ResourceName, limit string) {
	if strings.TrimSpace(limit) == "" {
		return
	}
	lq := resource.MustParse(limit)
	if r.Limits == nil {
		r.Limits = corev1.ResourceList{}
	}
	r.Limits[name] = lq
	if r.Requests == nil {
		r.Requests = corev1.ResourceList{}
	}
	if cur, ok := r.Requests[name]; !ok || cur.Cmp(lq) > 0 {
		r.Requests[name] = lq.DeepCopy()
	}
}

// BytesPerSecond 는 Mbit/s 를 바이트/초로 바꾼다(1 Mbit = 1,000,000 bit).
func BytesPerSecond(mbps int64) int64 { return mbps * 1000000 / 8 }

// RateLimitCopyCommand 는 복사 명령에 그 도구가 가진 속도 제한을 건다. 제한할 수 없으면 명령을 그대로 두고
// unavailable(사유) 를 돌려준다(속도 제한을 꾸며내지 않는다).
//   - rsync: --bwlimit=<KiB/s> (rsync 단위 1024 바이트)
//   - 캐시 복사 스크립트(python3 -c cacheCopyScript): pacing 판(cacheCopyScriptPaced) + 바이트/초 인자
//   - 그 밖(cp, tar, ...): 도구에 속도 제한 옵션이 없다 → unavailable
func RateLimitCopyCommand(cmd []string, mbps int64) ([]string, string) {
	if len(cmd) == 0 {
		return cmd, "unavailable(empty command)"
	}
	if mbps <= 0 {
		return cmd, "unavailable(no bandwidth limit configured)"
	}
	tool := cmd[0]
	if i := strings.LastIndex(tool, "/"); i >= 0 {
		tool = tool[i+1:]
	}
	switch {
	case tool == "rsync":
		kib := BytesPerSecond(mbps) / 1024
		if kib < 1 {
			kib = 1
		}
		out := append([]string{cmd[0], fmt.Sprintf("--bwlimit=%d", kib)}, cmd[1:]...)
		return out, fmt.Sprintf("applied(rsync --bwlimit=%d KiB/s)", kib)
	case tool == "python3" && len(cmd) >= 3 && cmd[1] == "-c" && cmd[2] == cacheCopyScript:
		out := append([]string{cmd[0], cmd[1], cacheCopyScriptPaced}, cmd[3:]...)
		out = append(out, strconv.FormatInt(BytesPerSecond(mbps), 10))
		return out, fmt.Sprintf("applied(copy script pacing %d bytes/s)", BytesPerSecond(mbps))
	}
	return cmd, fmt.Sprintf("unavailable(%s has no rate-limit option in this helper)", tool)
}

// ApplyWorkCapsToHelperPod 는 오케스트레이터가 만든 보조 파드(사용자 컨테이너가 없는 파드)에 상한을 건다.
// 꺼져 있으면 파드를 건드리지 않고 nil 을 돌려준다. 켜져 있으면 기록을 돌려준다(applied_to 에 파드 이름).
func ApplyWorkCapsToHelperPod(pod *corev1.Pod, caps WorkCaps) *types.WorkCapsRecord {
	rec := caps.Record()
	if rec == nil || pod == nil {
		return rec
	}
	toolLayers := []string{}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		capResources(&c.Resources, corev1.ResourceCPU, caps.CPULimit)
		capResources(&c.Resources, corev1.ResourceMemory, caps.MemoryLimit)
		if caps.BandwidthMbps > 0 {
			var layer string
			c.Command, layer = RateLimitCopyCommand(c.Command, caps.BandwidthMbps)
			toolLayers = append(toolLayers, layer)
		}
	}
	if caps.BandwidthMbps > 0 {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		q := fmt.Sprintf("%dM", caps.BandwidthMbps)
		pod.Annotations[CNIEgressBandwidthAnnotation] = q
		pod.Annotations[CNIIngressBandwidthAnnotation] = q
		rec.BandwidthLayers[BandwidthLayerTool] = strings.Join(dedupe(toolLayers), "; ")
		rec.BandwidthLayers[BandwidthLayerCNI] = cniAnnotationScope
	} else {
		rec.BandwidthLayers[BandwidthLayerTool] = "unavailable(no bandwidth limit configured)"
		rec.BandwidthLayers[BandwidthLayerCNI] = "unavailable(no bandwidth limit configured)"
	}
	if caps.CPULimit != "" || caps.MemoryLimit != "" || caps.BandwidthMbps > 0 {
		rec.AppliedTo = append(rec.AppliedTo, pod.Namespace+"/"+pod.Name)
	}
	return rec
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// LayersText 는 [CAPS] 로그의 layers 필드다: tool=...,cni_annotation=...
func LayersText(layers map[string]string) string {
	keys := make([]string, 0, len(layers))
	for k := range layers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+layers[k])
	}
	return strings.Join(parts, ",")
}

// CapsLogLine 은 [CAPS] 로그 한 줄이다(비어 있는 값은 "-").
func CapsLogLine(kind, id, pod string, rec *types.WorkCapsRecord) string {
	if rec == nil {
		return ""
	}
	bw := "-"
	if rec.BandwidthMbps > 0 {
		bw = fmt.Sprintf("%dMbps", rec.BandwidthMbps)
	}
	return fmt.Sprintf("[CAPS] %s=%s pod=%s cpu=%s mem=%s bw=%s layers=%s", kind, id, dash(pod), dash(rec.CPULimit), dash(rec.MemoryLimit), bw, LayersText(rec.BandwidthLayers))
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
