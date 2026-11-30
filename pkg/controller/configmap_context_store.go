// Package controller는 Kubernetes ConfigMap 기반 ContextEnvelope 저장소를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
)

const (
	contextConfigMapLabelKey   = "keti.apollo/context"
	contextConfigMapLabelValue = "true"
	contextConfigMapDataKey    = "context.json"
	contextTTL                 = 10 * time.Minute // 기본값(CONTEXT_TTL 미설정 시)
	contextPayloadMaxBytes     = 65536
)

var (
	ErrContextExpired         = errors.New("context expired")
	ErrContextPayloadTooLarge = errors.New("context payload exceeds 65536 bytes")
)

// ConfigMapContextStore는 namespace/run/stage별 Context를 단일 ConfigMap으로 저장한다.
type ConfigMapContextStore struct {
	client kubernetes.Interface
	now    func() time.Time
	ttl    time.Duration
}

// ContextStoreOption은 ConfigMapContextStore 설정이다.
type ContextStoreOption func(*ConfigMapContextStore)

// WithContextTTL은 Context 유효기간(갱신마다 연장)을 지정한다. 워크플로 실행 시간보다 길어야
// 실행 중 P6 CAS 갱신이 만료로 실패하지 않는다. 0 이하면 기본값.
func WithContextTTL(d time.Duration) ContextStoreOption {
	return func(s *ConfigMapContextStore) {
		if d > 0 {
			s.ttl = d
		}
	}
}

// NewConfigMapContextStore는 운영용 ConfigMap ContextStore를 생성한다.
func NewConfigMapContextStore(client kubernetes.Interface, opts ...ContextStoreOption) *ConfigMapContextStore {
	s := &ConfigMapContextStore{client: client, now: time.Now, ttl: contextTTL}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Put은 scope key의 최신 revision을 CAS로 갱신한다.
func (s *ConfigMapContextStore) Put(ctx context.Context, envelope *types.ContextEnvelopeV1, expectedRevision int64) (*types.ContextEnvelopeV1, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap context store is not configured")
	}
	if err := validateContextEnvelope(envelope); err != nil {
		return nil, err
	}
	namespace, name := contextConfigMapLocation(envelope.Scope)
	configMaps := s.client.CoreV1().ConfigMaps(namespace)
	existing, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if expectedRevision != 0 {
			return nil, revisionConflict(expectedRevision, 0)
		}
		saved := s.newRevision(envelope, nil)
		payload, err := marshalContextPayload(saved)
		if err != nil {
			return nil, err
		}
		_, err = configMaps.Create(ctx, newContextConfigMap(name, payload), metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil, revisionConflict(expectedRevision, -1)
		}
		if err != nil {
			return nil, fmt.Errorf("create context configmap: %w", err)
		}
		return saved, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get context configmap: %w", err)
	}
	current, err := decodeContextConfigMap(existing)
	if err != nil {
		return nil, err
	}
	if s.isExpired(current) {
		if expectedRevision != 0 {
			return nil, revisionConflict(expectedRevision, 0)
		}
		err := configMaps.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &existing.ResourceVersion}})
		if err == nil || apierrors.IsNotFound(err) {
			return s.Put(ctx, envelope, expectedRevision)
		}
		// 만료 정리 실패는 치명적이지 않다(예: RBAC에 configmaps delete 없음) — 만료 내용을 새 revision 1로 덮어쓴다.
		// 덮어쓰기는 같은 resourceVersion에 대한 Update라 동시 갱신과 충돌하면 CAS 충돌로 돌려준다.
		log.Printf("[ContextStore] expired context %s/%s delete failed, overwriting in place: %v", namespace, name, err)
		saved := s.newRevision(envelope, nil)
		payload, err := marshalContextPayload(saved)
		if err != nil {
			return nil, err
		}
		existing.Data = map[string]string{contextConfigMapDataKey: payload}
		if _, err := configMaps.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
			if apierrors.IsConflict(err) {
				return nil, revisionConflict(expectedRevision, current.Revision)
			}
			return nil, fmt.Errorf("overwrite expired context configmap: %w", err)
		}
		return saved, nil
	}
	if current.Revision != expectedRevision {
		return nil, revisionConflict(expectedRevision, current.Revision)
	}
	saved := s.newRevision(envelope, current)
	payload, err := marshalContextPayload(saved)
	if err != nil {
		return nil, err
	}
	existing.Data[contextConfigMapDataKey] = payload
	_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return nil, revisionConflict(expectedRevision, current.Revision)
	}
	if err != nil {
		return nil, fmt.Errorf("update context configmap: %w", err)
	}
	return saved, nil
}

// Get은 context_id에 해당하는 최신 미만료 Context를 조회한다.
func (s *ConfigMapContextStore) Get(ctx context.Context, contextID string) (*types.ContextEnvelopeV1, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap context store is not configured")
	}
	items, err := s.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: contextConfigMapLabelKey + "=" + contextConfigMapLabelValue})
	if err != nil {
		return nil, fmt.Errorf("list context configmaps: %w", err)
	}
	var latest *types.ContextEnvelopeV1
	for index := range items.Items {
		envelope, decodeErr := decodeContextConfigMap(&items.Items[index])
		if decodeErr != nil || envelope.ContextID != contextID || s.isExpired(envelope) {
			continue
		}
		if latest == nil || envelope.Revision > latest.Revision {
			latest = envelope
		}
	}
	if latest == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "contexts"}, contextID)
	}
	return latest, nil
}

// GetLatest은 ConfigMap key로 최신 Context를 조회한다.
func (s *ConfigMapContextStore) GetLatest(ctx context.Context, namespace, runID, stageID string) (*types.ContextEnvelopeV1, error) {
	if s == nil || s.client == nil {
		return nil, fmt.Errorf("configmap context store is not configured")
	}
	_, name := contextConfigMapLocation(types.ContextScope{Namespace: namespace, RunID: runID, StageID: stageID})
	item, err := s.client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	envelope, err := decodeContextConfigMap(item)
	if err != nil {
		return nil, err
	}
	if s.isExpired(envelope) {
		return nil, ErrContextExpired
	}
	return envelope, nil
}

// GarbageCollect은 만료된 Context ConfigMap을 삭제한다.
func (s *ConfigMapContextStore) GarbageCollect(ctx context.Context) error {
	items, err := s.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: contextConfigMapLabelKey + "=" + contextConfigMapLabelValue})
	if err != nil {
		return fmt.Errorf("list context configmaps for gc: %w", err)
	}
	// 한 건 삭제가 거부돼도 나머지는 계속 정리한다(주기 GC가 첫 실패에서 멈추지 않게). 실패는 모아서 돌려준다.
	var errs []error
	for index := range items.Items {
		envelope, decodeErr := decodeContextConfigMap(&items.Items[index])
		if decodeErr != nil || s.isExpired(envelope) {
			if err := s.client.CoreV1().ConfigMaps(items.Items[index].Namespace).Delete(ctx, items.Items[index].Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("delete expired context configmap %s/%s: %w", items.Items[index].Namespace, items.Items[index].Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// StartGarbageCollector는 1분 주기로 만료 Context를 정리한다.
func (s *ConfigMapContextStore) StartGarbageCollector(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.GarbageCollect(ctx); err != nil {
				log.Printf("[ContextStore] gc: %v", err)
			}
		}
	}
}

func contextConfigMapLocation(scope types.ContextScope) (string, string) {
	key := strings.TrimSpace(scope.Namespace) + "\x00" + strings.TrimSpace(scope.RunID) + "\x00" + strings.TrimSpace(scope.StageID)
	digest := sha256.Sum256([]byte(key))
	return strings.TrimSpace(scope.Namespace), "keti-context-" + hex.EncodeToString(digest[:16])
}

func validateContextEnvelope(envelope *types.ContextEnvelopeV1) error {
	if envelope == nil || strings.TrimSpace(envelope.ContextID) == "" || strings.TrimSpace(envelope.Scope.Namespace) == "" || strings.TrimSpace(envelope.Scope.RunID) == "" || strings.TrimSpace(envelope.Scope.StageID) == "" {
		return fmt.Errorf("context_id, namespace, run_id, and stage_id are required")
	}
	return nil
}

func (s *ConfigMapContextStore) newRevision(input, current *types.ContextEnvelopeV1) *types.ContextEnvelopeV1 {
	now := s.now().UTC()
	saved := *input
	saved.APIVersion = "context.apollo.keti/v1"
	saved.Revision = 1
	saved.CreatedAt = now
	if current != nil {
		saved.Revision = current.Revision + 1
		saved.CreatedAt = current.CreatedAt
	}
	saved.UpdatedAt = now
	ttl := s.ttl
	if ttl <= 0 {
		ttl = contextTTL
	}
	saved.ExpiresAt = now.Add(ttl)
	return &saved
}

func (s *ConfigMapContextStore) isExpired(envelope *types.ContextEnvelopeV1) bool {
	return !envelope.ExpiresAt.After(s.now().UTC())
}

func newContextConfigMap(name, payload string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{contextConfigMapLabelKey: contextConfigMapLabelValue}}, Data: map[string]string{contextConfigMapDataKey: payload}}
}

func marshalContextPayload(envelope *types.ContextEnvelopeV1) (string, error) {
	payload, err := json.Marshal(envelope)
	if err != nil {
		return "", fmt.Errorf("encode context payload: %w", err)
	}
	if len(payload) > contextPayloadMaxBytes {
		return "", ErrContextPayloadTooLarge
	}
	return string(payload), nil
}

func decodeContextConfigMap(item *corev1.ConfigMap) (*types.ContextEnvelopeV1, error) {
	payload := item.Data[contextConfigMapDataKey]
	if payload == "" {
		return nil, fmt.Errorf("context configmap %s/%s has no %s", item.Namespace, item.Name, contextConfigMapDataKey)
	}
	var envelope types.ContextEnvelopeV1
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return nil, fmt.Errorf("decode context configmap %s/%s: %w", item.Namespace, item.Name, err)
	}
	return &envelope, nil
}

func revisionConflict(expected, actual int64) error {
	return fmt.Errorf("%w: expected=%d actual=%d", ErrContextRevisionConflict, expected, actual)
}
