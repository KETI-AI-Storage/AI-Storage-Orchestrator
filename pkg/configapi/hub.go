package configapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeWriter 는 설정 ConfigMap 의 키 1개를 쓴다. 없으면 만든다.
// 권한은 ClusterRole ai-storage-orchestrator-config-api 에서 resourceNames 로 설정 ConfigMap 3개에만 열려 있다.
type KubeWriter struct {
	Clientset kubernetes.Interface
}

// WriteConfigMapKey 는 그 키만 바꾸고 나머지 키는 그대로 둔다.
func (w *KubeWriter) WriteConfigMapKey(ctx context.Context, namespace, name, key, body string) error {
	if w.Clientset == nil {
		return fmt.Errorf("no kubernetes client")
	}
	cms := w.Clientset.CoreV1().ConfigMaps(namespace)
	cm, err := cms.Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace,
				Labels: map[string]string{"app": "ai-storage-orchestrator", "keti.io/config-api": "true"}},
			Data: map[string]string{key: body},
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	next := cm.DeepCopy()
	if next.Data == nil {
		next.Data = map[string]string{}
	}
	next.Data[key] = body
	_, err = cms.Update(ctx, next, metav1.UpdateOptions{})
	return err
}

// HubRecorder 는 변경 이력을 insight-hub 에 남긴다(파드가 바뀌어도 남는 정본).
type HubRecorder struct {
	// Endpoint 는 허브 HTTP 주소다(예: http://insight-hub.keti.svc.cluster.local:8081).
	Endpoint string
	Timeout  time.Duration
	Client   *http.Client
}

func (h *HubRecorder) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	t := h.Timeout
	if t <= 0 {
		t = 10 * time.Second
	}
	return &http.Client{Timeout: t}
}

func (h *HubRecorder) url() string {
	return strings.TrimRight(h.Endpoint, "/") + "/api/v1/config-changes"
}

// Probe 는 지금 이력을 남길 수 있는지 본다(읽기 1회). 실패하면 변경을 시작하지 않는다.
func (h *HubRecorder) Probe(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url()+"?limit=1", nil)
	if err != nil {
		return err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub HTTP %d", resp.StatusCode)
	}
	return nil
}

// Record 는 이력 1건을 남긴다.
func (h *HubRecorder) Record(ctx context.Context, c ChangeRecord) error {
	body, err := json.Marshal(c)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// ChangeHistory 는 허브에서 변경 이력을 읽어 그대로 돌려준다(조회 API 프록시).
func (h *HubRecorder) ChangeHistory(ctx context.Context, query string) ([]byte, error) {
	u := h.url()
	if q := strings.TrimSpace(query); q != "" {
		u += "?" + q
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}
