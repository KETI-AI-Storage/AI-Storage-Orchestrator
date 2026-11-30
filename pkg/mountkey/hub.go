package mountkey

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

// 마운트 실증을 Insight Hub 에도 기록한다(v2.13).
//
// 왜: 목적지 판정의 근거가 노드 라벨뿐이었고 그 라벨을 쓰는 것은 수동 프로브 스크립트뿐이라, 유효기간(기본 168h)이
// 지나면 목적지 후보가 0개가 됐다. 이제 insight-scope 가 관측을 허브에 쌓고 정책 엔진이 허브를 먼저 읽는다.
// 마이그레이션은 "실제 마운트"를 하는 유일한 경로이므로, 그 결과(성공·FailedMount)를 허브에도 남긴다 —
// 이동 직전 확인(mountEvidence=pending-jit)으로 고른 목적지의 판정 근거가 바로 이것이다.
//
// 노드 라벨 피드백(ReportMountFailure)은 그대로 둔다. 허브 기록은 더하는 것이고, 실패해도 마이그레이션에 영향이 없다.
const (
	defaultHubHTTPEndpoint = "http://insight-hub.keti.svc.cluster.local:8081"
	hubSubmitTimeout       = 10 * time.Second

	// MethodMigrationMount 는 "마이그레이션이 실제로 마운트해 본 결과"라는 뜻이다.
	MethodMigrationMount = "migration-mount"
)

// Observation 은 실증 키 1개의 관측이다(insight-hub /api/v1/mount-evidence 규약).
type Observation struct {
	MountKey string `json:"mount_key"`
	Result   string `json:"result"`
	Method   string `json:"method"`
	Reason   string `json:"reason,omitempty"`
	TsUnixMs int64  `json:"ts_unix_ms,omitempty"`
}

type hubPayload struct {
	NodeName string        `json:"node_name"`
	Evidence []Observation `json:"evidence"`
}

// HubEndpoint 는 허브 HTTP 주소다(INSIGHT_HUB_HTTP_ENDPOINT, 없으면 기본값).
func HubEndpoint() string {
	if v := strings.TrimSpace(os.Getenv("INSIGHT_HUB_HTTP_ENDPOINT")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return defaultHubHTTPEndpoint
}

// HubEnabled 는 허브 기록을 할지 본다(MOUNT_EVIDENCE_HUB_ENABLED=false 면 끈다, 기본 켬).
func HubEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MOUNT_EVIDENCE_HUB_ENABLED"))) {
	case "false", "0", "no", "off":
		return false
	}
	return true
}

// SubmitHubEvidence 는 관측을 허브에 기록한다. 실패하면 오류만 돌려준다(호출 측에서 로그만 남긴다).
func SubmitHubEvidence(ctx context.Context, endpoint, node string, obs []Observation) error {
	if node == "" || len(obs) == 0 {
		return nil
	}
	body, err := json.Marshal(hubPayload{NodeName: node, Evidence: obs})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, hubSubmitTimeout)
	defer cancel()
	url := strings.TrimRight(endpoint, "/") + "/api/v1/mount-evidence"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s %s", url, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// FailedMountKeys 는 파드의 FailedMount 이벤트에서 실패한 볼륨의 실증 키와 사유를 뽑는다(키 순서는 이벤트 순서).
func FailedMountKeys(ctx context.Context, cs kubernetes.Interface, ns, podName string) ([]Observation, error) {
	evs, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("involvedObject.name", podName).String()})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []Observation{}
	for _, e := range evs.Items {
		if e.Reason != "FailedMount" || e.InvolvedObject.Name != podName {
			continue
		}
		m := failedVolume.FindStringSubmatch(e.Message)
		if m == nil {
			continue
		}
		key, ok := pvKey(ctx, cs, m[1])
		if !ok || seen[key] {
			continue
		}
		msg := e.Message
		if len(msg) > 200 {
			msg = msg[:200]
		}
		seen[key] = true
		out = append(out, Observation{MountKey: key, Result: "fail", Method: MethodMigrationMount, Reason: "FailedMount: " + msg})
	}
	return out, nil
}

// PodMountKeys 는 파드가 마운트하는 PVC 들의 실증 키다(파드가 Running 이면 그 키들은 실제로 마운트된 것이다).
func PodMountKeys(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod) ([]string, error) {
	if pod == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	var keys []string
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		pvc, err := cs.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, v.PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
		if err != nil {
			return keys, err
		}
		if pvc.Spec.VolumeName == "" {
			continue
		}
		key, ok := pvKey(ctx, cs, pvc.Spec.VolumeName)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	return keys, nil
}
