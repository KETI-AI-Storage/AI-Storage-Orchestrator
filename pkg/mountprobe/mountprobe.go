// Package mountprobe는 목적지 후보 노드가 워크로드 저장소를 실제로 마운트할 수 있는지 확인 파드 1회로 판정한다.
//
// 왜 필요한가: 마이그레이션 목적지는 "그 노드가 이동 파드의 볼륨을 마운트할 수 있다"는 근거가 있어야 한다.
// 그 근거는 노드 라벨(수동 프로브)과 insight-scope 관측(활성 마운트)뿐이고, 유휴 노드는 둘 다 없을 수 있다.
// 이 패키지는 **이동 전에** 후보 노드에서 확인 파드를 한 번 띄워 판정한다 — 이동을 시도해 보고 실패로 배우는 방식이 아니다.
//
// 안전 규칙(실증 운영 규칙과 같다):
//   - 워크로드 네임스페이스(기본 ai-storage-workloads)의 **Bound ReadWriteMany PVC만** 읽기 전용으로 마운트한다.
//     RWO(checkpoint-*)·다른 네임스페이스 PVC·Pending PVC 는 쓰지 않는다. PVC 를 새로 만들지 않는다.
//   - 확인 파드는 `stat` 한 번만 하고 끝나며, 판정 즉시 삭제한다.
//   - nodeName 고정(스케줄러를 거치지 않는다), GPU 요청 없음, cpu 10m·memory 16Mi.
//   - 라벨 keti-ai-storage-injection=disabled 로 웹훅 주입에서 제외되고, Kueue 큐 라벨을 붙이지 않는다.
//   - 노드 라벨·annotation 을 쓰지 않는다(결과는 Insight Hub 의 mount_evidence 에만 기록한다).
package mountprobe

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"

	"ai-storage-orchestrator/pkg/mountkey"
)

const (
	// MethodProbePod 는 "이동 전 확인 파드로 판정했다"는 뜻이다(허브 mount_evidence.method).
	MethodProbePod = "probe-pod"

	// InjectionDisabledLabel 은 웹훅 objectSelector 가 제외하는 라벨이다(사이드카 주입·schedulerName·큐 라벨 모두 건너뛴다).
	InjectionDisabledLabel = "keti-ai-storage-injection"
	// DiagExcludeLabel 은 진단이 이 파드를 표본으로 쓰지 않게 한다.
	DiagExcludeLabel = "keti.apollo/diag-exclude"

	defaultNamespace = "ai-storage-workloads"
	defaultImage     = "busybox:1.36"
	// 4.82 실측: 닿지 않는 NFS export 를 가리키는 PVC 로 확인 파드를 띄우면 kubelet 의 FailedMount
	// ("mount.nfs: Network is unreachable")가 약 2분 40초 뒤에 나온다. 그보다 짧게 끊으면 "마운트 불가"를
	// unknown 으로만 보고한다. 그래서 기본 예산을 4분으로 둔다 — 마운트 되는 노드는 보통 10초 안에 ok 다.
	defaultTimeout   = 4 * time.Minute
	defaultInterval  = 24 * time.Hour
	probeMountPath   = "/probe"
)

// Result 는 확인 결과다. Result 는 허브와 같은 값만 쓴다: ok | fail | unknown.
//
//	ok      그 노드에서 그 저장소를 읽기 전용으로 마운트하고 stat 까지 됐다.
//	fail    마운트하지 못했다(FailedMount 등). 그 노드는 목적지에서 제외한다.
//	unknown 확인하지 못했다(쓸 수 있는 PVC 없음·시간 초과 등). 성공도 실패도 아니다.
type Result struct {
	Result string
	Method string
	Reason string
	PVC    string
	Pod    string
}

// Config 는 확인 파드 설정이다. 전부 환경변수로 덮어쓸 수 있다.
type Config struct {
	Namespace string        // MOUNT_PROBE_NAMESPACE
	Image     string        // MOUNT_PROBE_IMAGE
	Timeout   time.Duration // MOUNT_PROBE_TIMEOUT
	Interval  time.Duration // MOUNT_PROBE_INTERVAL (주기 실행)
	Enabled   bool          // MOUNT_PROBE_ENABLED
}

// ConfigFromEnv 는 환경변수에서 설정을 읽는다.
func ConfigFromEnv() Config {
	c := Config{Namespace: defaultNamespace, Image: defaultImage, Timeout: defaultTimeout, Interval: defaultInterval, Enabled: true}
	if v := strings.TrimSpace(os.Getenv("MOUNT_PROBE_NAMESPACE")); v != "" {
		c.Namespace = v
	}
	if v := strings.TrimSpace(os.Getenv("MOUNT_PROBE_IMAGE")); v != "" {
		c.Image = v
	}
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("MOUNT_PROBE_TIMEOUT"))); err == nil && d >= 10*time.Second {
		c.Timeout = d
	}
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("MOUNT_PROBE_INTERVAL"))); err == nil && d >= time.Minute {
		c.Interval = d
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MOUNT_PROBE_ENABLED"))) {
	case "false", "0", "no", "off":
		c.Enabled = false
	}
	return c
}

// ProbeTarget 은 확인에 쓸 PVC 1개다.
type ProbeTarget struct {
	PVC      string
	MountKey string
}

// SelectPVC 는 실증 키에 맞는 확인용 PVC 를 고른다.
// 조건: cfg.Namespace 안, 삭제 중이 아님, Bound, ReadWriteMany. 이름순으로 첫 번째.
// 조건에 맞는 PVC 가 없으면 사유와 함께 (nil, 사유) 를 돌려준다 — 그 경우 확인하지 않는다(RWO 를 쓰지 않는다).
func SelectPVC(ctx context.Context, cs kubernetes.Interface, cfg Config, mountKey string) (*ProbeTarget, string) {
	list, err := cs.CoreV1().PersistentVolumeClaims(cfg.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Sprintf("%s PVC 조회 실패: %v", cfg.Namespace, err)
	}
	var sawBoundRWO, sawPending bool
	best := ""
	for i := range list.Items {
		c := &list.Items[i]
		if c.DeletionTimestamp != nil {
			continue
		}
		if c.Status.Phase != corev1.ClaimBound {
			sawPending = true
			continue
		}
		rwx := false
		for _, m := range c.Spec.AccessModes {
			if m == corev1.ReadWriteMany {
				rwx = true
			}
		}
		if !rwx {
			sawBoundRWO = true
			continue
		}
		if c.Spec.VolumeName == "" {
			continue
		}
		key, ok := mountkey.PVKeyForVolume(ctx, cs, c.Spec.VolumeName)
		if !ok || key != mountKey {
			continue
		}
		if best == "" || c.Name < best {
			best = c.Name
		}
	}
	if best == "" {
		why := fmt.Sprintf("%s 에 실증 키 %s 를 덮는 Bound ReadWriteMany PVC 가 없어 확인하지 않음", cfg.Namespace, mountKey)
		if sawBoundRWO {
			why += "(ReadWriteOnce PVC 는 쓰지 않는다)"
		}
		if sawPending {
			why += "(Bound 아닌 PVC 는 건너뜀)"
		}
		return nil, why
	}
	return &ProbeTarget{PVC: best, MountKey: mountKey}, ""
}

// PodName 은 확인 파드 이름이다(63자 이내, 노드·키·실행 구분자 포함).
func PodName(node, mountKey, run string) string {
	clean := func(s string, n int) string {
		s = strings.ToLower(strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
				return r
			case r >= 'A' && r <= 'Z':
				return r + 32
			}
			return '-'
		}, s))
		s = strings.Trim(s, "-")
		if len(s) > n {
			s = strings.Trim(s[:n], "-")
		}
		return s
	}
	return fmt.Sprintf("mount-probe-%s-%s-%s", clean(node, 20), clean(mountKey, 18), clean(run, 8))
}

// BuildPod 는 확인 파드 명세를 만든다. 이 함수는 클러스터를 건드리지 않으므로 규칙을 시험으로 고정할 수 있다.
func BuildPod(cfg Config, node string, t ProbeTarget, run string) *corev1.Pod {
	grace := int64(0)
	deadline := int64(cfg.Timeout / time.Second)
	if deadline < 30 {
		deadline = 30
	}
	automount := false
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      PodName(node, t.MountKey, run),
			Namespace: cfg.Namespace,
			Labels: map[string]string{
				"app":                          "ai-storage-mount-probe",
				"app.kubernetes.io/managed-by": "ai-storage-orchestrator",
				InjectionDisabledLabel:         "disabled",
				DiagExcludeLabel:               "true",
			},
			Annotations: map[string]string{
				"keti.apollo/mount-probe-key":  t.MountKey,
				"keti.apollo/mount-probe-node": node,
			},
		},
		Spec: corev1.PodSpec{
			// nodeName 고정 = 스케줄링 자체를 거치지 않는다(ai-storage-scheduler·Kueue 경유 없음).
			NodeName:                      node,
			SchedulerName:                 "default-scheduler",
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         &deadline,
			TerminationGracePeriodSeconds: &grace,
			AutomountServiceAccountToken:  &automount,
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           cfg.Image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				// stat 한 번만 한다(데이터를 읽거나 쓰지 않는다). 출력은 파드 로그에 남아 증거가 된다.
				Command: []string{"stat", probeMountPath},
				VolumeMounts: []corev1.VolumeMount{{
					Name: "probe", MountPath: probeMountPath, ReadOnly: true,
				}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
				},
			}},
			Volumes: []corev1.Volume{{
				Name: "probe",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: t.PVC, ReadOnly: true,
				}},
			}},
		},
	}
}

// Probe 는 node 가 mountKey 저장소를 마운트할 수 있는지 확인 파드 1회로 판정하고, 파드를 지운다.
// 노드에 아무것도 쓰지 않는다. now·sleep 은 시험에서 바꿔 끼운다.
func Probe(ctx context.Context, cs kubernetes.Interface, cfg Config, node, mountKey, run string) Result {
	target, why := SelectPVC(ctx, cs, cfg, mountKey)
	if target == nil {
		return Result{Result: "unknown", Method: MethodProbePod, Reason: why}
	}
	pod := BuildPod(cfg, node, *target, run)
	res := Result{Method: MethodProbePod, PVC: target.PVC, Pod: pod.Name}
	created, err := cs.CoreV1().Pods(cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_ = Delete(context.Background(), cs, cfg, pod.Name)
		created, err = cs.CoreV1().Pods(cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	}
	if err != nil {
		res.Result = "unknown"
		res.Reason = fmt.Sprintf("확인 파드 생성 실패: %v", err)
		return res
	}
	defer func() {
		if derr := Delete(context.Background(), cs, cfg, created.Name); derr != nil {
			res.Reason += fmt.Sprintf(" (확인 파드 삭제 실패: %v)", derr)
		}
	}()

	deadline := time.Now().Add(cfg.Timeout)
	for {
		cur, gerr := cs.CoreV1().Pods(cfg.Namespace).Get(ctx, created.Name, metav1.GetOptions{})
		if gerr == nil {
			switch cur.Status.Phase {
			case corev1.PodSucceeded:
				res.Result = "ok"
				res.Reason = fmt.Sprintf("%s 를 %s 에서 읽기 전용 마운트·stat 성공(pvc=%s)", mountKey, node, target.PVC)
				return res
			case corev1.PodFailed:
				res.Result = "fail"
				res.Reason = fmt.Sprintf("확인 파드 실패(reason=%s message=%s)", cur.Status.Reason, trim(cur.Status.Message, 160))
				return res
			}
		}
		if msg := failedMountMessage(ctx, cs, cfg.Namespace, created.Name); msg != "" {
			res.Result = "fail"
			res.Reason = trim(msg, 200)
			return res
		}
		if !time.Now().Before(deadline) {
			res.Result = "unknown"
			res.Reason = fmt.Sprintf("확인 시간 초과(%s): 마운트 성공·실패를 판정하지 못함", cfg.Timeout)
			return res
		}
		select {
		case <-ctx.Done():
			res.Result = "unknown"
			res.Reason = fmt.Sprintf("확인 중단: %v", ctx.Err())
			return res
		case <-time.After(2 * time.Second):
		}
	}
}

// Delete 는 확인 파드를 지운다(없으면 성공으로 본다).
func Delete(ctx context.Context, cs kubernetes.Interface, cfg Config, name string) error {
	grace := int64(0)
	err := cs.CoreV1().Pods(cfg.Namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// volumeFailureReasons 는 "그 노드가 이 볼륨을 붙이지 못했다"는 kubelet·attach 이벤트다.
var volumeFailureReasons = map[string]bool{"FailedMount": true, "FailedAttachVolume": true, "FailedMapVolume": true}

// failedMountMessage 는 그 파드의 볼륨 실패 이벤트 메시지를 돌려준다(없으면 "").
func failedMountMessage(ctx context.Context, cs kubernetes.Interface, ns, pod string) string {
	evs, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.name", pod).String()})
	if err != nil {
		return ""
	}
	for _, e := range evs.Items {
		if volumeFailureReasons[e.Reason] && e.InvolvedObject.Name == pod {
			return e.Reason + ": " + e.Message
		}
	}
	return ""
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
