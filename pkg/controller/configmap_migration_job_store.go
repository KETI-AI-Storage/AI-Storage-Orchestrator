// Package controller는 Kubernetes ConfigMap 기반 Migration job 저장소를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-11
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const migrationJobConfigMapLabel = "keti.apollo/migration-job"
const migrationJobConfigMapDataKey = "migration-job.json"

// ConfigMapMigrationJobStore는 MigrationController 상태를 workload namespace에 보존한다.
type ConfigMapMigrationJobStore struct {
	client kubernetes.Interface
}

// NewConfigMapMigrationJobStore는 운영 경로용 Migration job 저장소를 생성한다.
func NewConfigMapMigrationJobStore(client kubernetes.Interface) *ConfigMapMigrationJobStore {
	return &ConfigMapMigrationJobStore{client: client}
}

// Put은 Migration job을 생성하거나 최신 상태로 갱신한다.
func (s *ConfigMapMigrationJobStore) Put(ctx context.Context, record *MigrationJobRecord) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("configmap migration job store is not configured")
	}
	if record == nil || strings.TrimSpace(record.ID) == "" || record.Request == nil || strings.TrimSpace(record.Request.PodNamespace) == "" {
		return fmt.Errorf("migration id, request, and pod namespace are required")
	}
	configMaps := s.client.CoreV1().ConfigMaps(record.Request.PodNamespace)
	name := migrationJobConfigMapName(record.ID)
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		item, err := configMaps.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			payload, marshalErr := json.Marshal(record)
			if marshalErr != nil {
				return fmt.Errorf("encode migration job: %w", marshalErr)
			}
			_, createErr := configMaps.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{migrationJobConfigMapLabel: "true", "keti.apollo/migration-id": record.ID}},
				Data:       map[string]string{migrationJobConfigMapDataKey: string(payload)},
			}, metav1.CreateOptions{})
			return createErr
		}
		if err != nil {
			return err
		}
		stored, decodeErr := decodeMigrationJobRecord(item)
		if decodeErr != nil {
			return decodeErr
		}
		payload, marshalErr := json.Marshal(mergeMigrationJobRecord(stored, record))
		if marshalErr != nil {
			return fmt.Errorf("encode migration job: %w", marshalErr)
		}
		if item.Data == nil {
			item.Data = map[string]string{}
		}
		item.Data[migrationJobConfigMapDataKey] = string(payload)
		_, updateErr := configMaps.Update(ctx, item, metav1.UpdateOptions{})
		return updateErr
	})
}

func mergeMigrationJobRecord(stored, incoming *MigrationJobRecord) *MigrationJobRecord {
	if stored == nil || !migrationStatusIsTerminal(stored.Status) {
		return incoming
	}
	merged := *stored
	// 종료 후에도 ActionResult의 관측 메타데이터는 단조롭게 보강될 수 있어야 한다.
	if incoming.TraceID != "" {
		merged.TraceID = incoming.TraceID
	}
	if incoming.ActionID != "" {
		merged.ActionID = incoming.ActionID
	}
	if incoming.IdempotencyKey != "" {
		merged.IdempotencyKey = incoming.IdempotencyKey
	}
	if incoming.TargetRef != nil && incoming.TargetRef.UID != "" {
		merged.TargetRef = cloneMigrationTargetReference(incoming.TargetRef)
	}
	if incoming.ActionStatus != "" {
		merged.ActionStatus = incoming.ActionStatus
	}
	if incoming.BeforeSnapshotRef != "" {
		merged.BeforeSnapshotRef = incoming.BeforeSnapshotRef
	}
	if incoming.AfterSnapshotRef != "" {
		merged.AfterSnapshotRef = incoming.AfterSnapshotRef
	}
	if incoming.CooldownKey != "" {
		merged.CooldownKey = incoming.CooldownKey
	}
	if incoming.CooldownUntil.After(merged.CooldownUntil) {
		merged.CooldownUntil = incoming.CooldownUntil
	}
	merged.Outbox = mergeMigrationOutbox(stored.Outbox, incoming.Outbox)
	return &merged
}

func migrationStatusIsTerminal(status types.MigrationStatus) bool {
	return status == types.MigrationStatusCompleted || status == types.MigrationStatusFailed || status == types.MigrationStatusCancelled || status == types.MigrationStatusRejected
}

func mergeMigrationOutbox(stored, incoming []types.ActionOutboxEntry) []types.ActionOutboxEntry {
	merged := append([]types.ActionOutboxEntry(nil), stored...)
	indexes := make(map[string]int, len(merged))
	for index := range merged {
		indexes[merged[index].EventID] = index
	}
	for _, candidate := range incoming {
		index, exists := indexes[candidate.EventID]
		if !exists {
			indexes[candidate.EventID] = len(merged)
			merged = append(merged, candidate)
			continue
		}
		current := merged[index]
		if migrationOutboxRank(candidate.Status) > migrationOutboxRank(current.Status) ||
			(migrationOutboxRank(candidate.Status) == migrationOutboxRank(current.Status) && candidate.Attempts > current.Attempts) {
			merged[index] = candidate
		}
	}
	return merged
}

func migrationOutboxRank(status string) int {
	switch status {
	case "delivered", "dead-letter":
		return 3
	case "retry":
		return 2
	case "pending":
		return 1
	default:
		return 0
	}
}

// Get은 migration_id로 저장된 job을 조회한다.
func (s *ConfigMapMigrationJobStore) Get(ctx context.Context, migrationID string) (*MigrationJobRecord, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	for index := range items.Items {
		if items.Items[index].Labels["keti.apollo/migration-id"] == migrationID {
			return decodeMigrationJobRecord(&items.Items[index])
		}
	}
	return nil, fmt.Errorf("migration job not found: %s", migrationID)
}

// List는 모든 namespace의 영속 Migration job을 반환한다.
func (s *ConfigMapMigrationJobStore) List(ctx context.Context) ([]*MigrationJobRecord, error) {
	items, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	records := make([]*MigrationJobRecord, 0, len(items.Items))
	for index := range items.Items {
		record, decodeErr := decodeMigrationJobRecord(&items.Items[index])
		if decodeErr != nil {
			return nil, decodeErr
		}
		records = append(records, record)
	}
	return records, nil
}

func (s *ConfigMapMigrationJobStore) list(ctx context.Context) (*corev1.ConfigMapList, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap migration job store is not configured")
	}
	return s.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: migrationJobConfigMapLabel + "=true"})
}

func migrationJobConfigMapName(migrationID string) string {
	digest := sha256.Sum256([]byte(migrationID))
	return "keti-migration-" + hex.EncodeToString(digest[:12])
}

func decodeMigrationJobRecord(item *corev1.ConfigMap) (*MigrationJobRecord, error) {
	if item == nil || item.Data[migrationJobConfigMapDataKey] == "" {
		return nil, fmt.Errorf("migration job configmap payload missing")
	}
	var record MigrationJobRecord
	if err := json.Unmarshal([]byte(item.Data[migrationJobConfigMapDataKey]), &record); err != nil {
		return nil, fmt.Errorf("decode migration job: %w", err)
	}
	return &record, nil
}
