package tier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const historyLabel = "keti.apollo/tier-move"

// ConfigMapHistory는 계층 이동 이력을 레코드당 ConfigMap 하나로 저장한다(KETI 자체 기록).
type ConfigMapHistory struct {
	Client    kubernetes.Interface
	Namespace string
}

// Record는 이동 레코드를 저장한다.
func (h *ConfigMapHistory) Record(ctx context.Context, rec MoveRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	d := sha256.Sum256([]byte(rec.MigrationID))
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "keti-tiermove-" + hex.EncodeToString(d[:10]), Namespace: h.Namespace,
		Labels: map[string]string{historyLabel: "true"}}, Data: map[string]string{"record.json": string(b)}}
	_, err = h.Client.CoreV1().ConfigMaps(h.Namespace).Create(ctx, cm, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("tier move history: %w", err)
	}
	return nil
}

// List는 저장된 이동 이력을 시작 시각 순으로 반환한다(pvc가 비면 전체).
func (h *ConfigMapHistory) List(ctx context.Context, namespace, pvc string) ([]MoveRecord, error) {
	items, err := h.Client.CoreV1().ConfigMaps(h.Namespace).List(ctx, metav1.ListOptions{LabelSelector: historyLabel + "=true"})
	if err != nil {
		return nil, err
	}
	var out []MoveRecord
	for _, it := range items.Items {
		var r MoveRecord
		if json.Unmarshal([]byte(it.Data["record.json"]), &r) != nil {
			continue
		}
		if pvc != "" && (r.PVC != pvc || r.Namespace != namespace) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out, nil
}

// ResolverAdapter는 Reader를 enrich.TierResolver 형태(tier, pool, source, reason)로 바꾼다.
type ResolverAdapter struct{ Reader Reader }

// ResolvePVC는 판정 결과를 평탄화한다. 근거가 storageclass/pv-label이면 source에 근거를 붙인다.
func (a ResolverAdapter) ResolvePVC(ctx context.Context, ns, pvc string) (string, string, string, string, error) {
	r, err := a.Reader.ResolvePVC(ctx, ns, pvc)
	if err != nil {
		// 판정 보류(조회 API 규격 미확정 등): provider가 출처·사유를 채웠으면 tier=unknown으로 그대로 전달한다.
		if r.Source == "" || r.Reason == "" {
			return "", "", "", "", err
		}
		src := r.Source
		if r.Basis != "" {
			src += "(" + r.Basis + ")"
		}
		return string(Unknown), "", src, r.Reason, nil
	}
	src := r.Source
	if r.Basis != "" {
		src += "(" + r.Basis + ")"
	}
	reason := r.Reason
	if r.Source == SourceSynthetic {
		if reason != "" {
			reason += "; "
		}
		reason += SyntheticNote()
	}
	return string(r.Tier), r.Pool, src, reason, nil
}
