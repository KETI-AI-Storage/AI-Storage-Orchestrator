// Package operatorfacade는 Kubernetes ConfigMap 기반 StorageSnapshot 저장소를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-08
package operatorfacade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"ai-storage-orchestrator/pkg/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const snapshotConfigMapLabel = "keti.apollo/storage-snapshot"
const snapshotConfigMapDataKey = "storage-snapshot.json"

// snapshotTraceLabel은 스냅샷 ConfigMap의 trace 라벨이다(v2.13). trace 조회는 이 라벨로만 LIST한다 — 예전에는 조회마다
// 스냅샷 ConfigMap 전체(4.82: ~1,000개)를 LIST·디코드해 P3 미리보기가 6~8 s 걸렸다.
const snapshotTraceLabel = "keti.apollo/snapshot-trace"

var labelSafeTrace = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)

// snapshotTraceLabelValue는 trace id가 라벨 값으로 쓸 수 있으면 그대로, 아니면 "h-"+sha256 앞 24자리다(결정적).
// 조회는 디코드한 trace_id를 다시 비교하므로 해시 충돌이 결과를 섞지 않는다.
func snapshotTraceLabelValue(traceID string) string {
	if labelSafeTrace.MatchString(traceID) && !strings.HasPrefix(traceID, "h-") {
		return traceID
	}
	d := sha256.Sum256([]byte(traceID))
	return "h-" + hex.EncodeToString(d[:12])
}

// ConfigMapSnapshotRepository는 before/after Snapshot을 ConfigMap에 영속 저장한다.
type ConfigMapSnapshotRepository struct {
	client    kubernetes.Interface
	namespace string
}

// NewConfigMapSnapshotRepository는 운영용 Snapshot 저장소를 생성한다.
func NewConfigMapSnapshotRepository(client kubernetes.Interface, namespace string) *ConfigMapSnapshotRepository {
	return &ConfigMapSnapshotRepository{client: client, namespace: namespace}
}

// Put은 Snapshot ID와 revision을 key로 ConfigMap을 생성하거나 갱신한다.
func (s *ConfigMapSnapshotRepository) Put(ctx context.Context, snapshot *types.StorageSnapshotV1) error {
	if s == nil || s.client == nil || snapshot == nil || strings.TrimSpace(s.namespace) == "" {
		return fmt.Errorf("configmap snapshot repository is not configured")
	}
	name := snapshotConfigMapName(snapshotReference(snapshot))
	configMaps := s.client.CoreV1().ConfigMaps(s.namespace)
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		payload, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		item, err := configMaps.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, createErr := configMaps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{snapshotConfigMapLabel: "true",
				snapshotTraceLabel: snapshotTraceLabelValue(snapshot.TraceID)}}, Data: map[string]string{snapshotConfigMapDataKey: string(payload)}}, metav1.CreateOptions{})
			return createErr
		}
		if err != nil {
			return err
		}
		if item.Data == nil {
			item.Data = map[string]string{}
		}
		item.Data[snapshotConfigMapDataKey] = string(payload)
		if item.Labels == nil {
			item.Labels = map[string]string{}
		}
		item.Labels[snapshotTraceLabel] = snapshotTraceLabelValue(snapshot.TraceID)
		_, updateErr := configMaps.Update(ctx, item, metav1.UpdateOptions{})
		return updateErr
	})
}

// Get은 Snapshot reference로 ConfigMap payload를 조회한다.
func (s *ConfigMapSnapshotRepository) Get(ctx context.Context, reference string) (*types.StorageSnapshotV1, error) {
	if s == nil || s.client == nil || strings.TrimSpace(s.namespace) == "" {
		return nil, fmt.Errorf("configmap snapshot repository is not configured")
	}
	item, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, snapshotConfigMapName(reference), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var snapshot types.StorageSnapshotV1
	if err := json.Unmarshal([]byte(item.Data[snapshotConfigMapDataKey]), &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

// GetLatestByTrace는 trace_id로 저장된 Snapshot ConfigMap을 순회해 CollectedAt이 가장 최신인
// 것을 반환한다(P1 io-probe 실측을 closed loop의 before snapshot으로 재사용하기 위함). 일치하는
// Snapshot이 없으면 (nil, nil)을 반환한다.
func (s *ConfigMapSnapshotRepository) GetLatestByTrace(ctx context.Context, traceID string) (*types.StorageSnapshotV1, error) {
	if s == nil || s.client == nil || strings.TrimSpace(s.namespace) == "" {
		return nil, fmt.Errorf("configmap snapshot repository is not configured")
	}
	all, err := s.byTrace(ctx, traceID)
	if err != nil {
		return nil, err
	}
	var latest *types.StorageSnapshotV1
	for _, snapshot := range all {
		if latest == nil || snapshot.CollectedAt.After(latest.CollectedAt) {
			latest = snapshot
		}
	}
	return latest, nil
}

// ListByTrace는 trace_id가 같은 Snapshot을 CollectedAt 오름차순으로 반환한다(단계 간 전송 계산용).
func (s *ConfigMapSnapshotRepository) ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error) {
	if s == nil || s.client == nil || strings.TrimSpace(s.namespace) == "" {
		return nil, fmt.Errorf("configmap snapshot repository is not configured")
	}
	out, err := s.byTrace(ctx, traceID)
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CollectedAt.Before(out[j].CollectedAt) })
	return out, nil
}

// byTrace는 trace 라벨이 맞는 ConfigMap과, 아직 trace 라벨이 없는 옛 ConfigMap만 LIST해 trace_id가 같은 스냅샷을 돌려준다.
func (s *ConfigMapSnapshotRepository) byTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error) {
	var out []*types.StorageSnapshotV1
	for _, sel := range []string{
		snapshotConfigMapLabel + "=true," + snapshotTraceLabel + "=" + snapshotTraceLabelValue(traceID),
		snapshotConfigMapLabel + "=true,!" + snapshotTraceLabel, // BackfillTraceLabels 전의 옛 ConfigMap
	} {
		items, err := s.client.CoreV1().ConfigMaps(s.namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			return nil, err
		}
		for index := range items.Items {
			var snapshot types.StorageSnapshotV1
			if err := json.Unmarshal([]byte(items.Items[index].Data[snapshotConfigMapDataKey]), &snapshot); err != nil || snapshot.TraceID != traceID {
				continue
			}
			copied := snapshot
			out = append(out, &copied)
		}
	}
	return out, nil
}

// BackfillTraceLabels는 trace 라벨이 없는 옛 스냅샷 ConfigMap에 라벨을 단다(시작 시 1회, 디코드 불가는 그대로 둔다).
// 라벨을 단 개수를 돌려준다. 끝나면 byTrace의 두 번째 LIST는 빈 결과가 된다.
func (s *ConfigMapSnapshotRepository) BackfillTraceLabels(ctx context.Context) (int, error) {
	if s == nil || s.client == nil || strings.TrimSpace(s.namespace) == "" {
		return 0, fmt.Errorf("configmap snapshot repository is not configured")
	}
	configMaps := s.client.CoreV1().ConfigMaps(s.namespace)
	items, err := configMaps.List(ctx, metav1.ListOptions{LabelSelector: snapshotConfigMapLabel + "=true,!" + snapshotTraceLabel})
	if err != nil {
		return 0, err
	}
	n := 0
	for index := range items.Items {
		item := items.Items[index]
		var snapshot types.StorageSnapshotV1
		if err := json.Unmarshal([]byte(item.Data[snapshotConfigMapDataKey]), &snapshot); err != nil {
			continue
		}
		item.Labels[snapshotTraceLabel] = snapshotTraceLabelValue(snapshot.TraceID)
		if _, err := configMaps.Update(ctx, &item, metav1.UpdateOptions{}); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue // 동시에 Put/삭제됨 — Put은 라벨을 단다
			}
			return n, err
		}
		n++
	}
	return n, nil
}

func snapshotConfigMapName(reference string) string {
	digest := sha256.Sum256([]byte(reference))
	return "keti-snapshot-" + hex.EncodeToString(digest[:12])
}
