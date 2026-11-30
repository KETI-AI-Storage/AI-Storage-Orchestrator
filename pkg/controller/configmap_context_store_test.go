// Package controller는 ConfigMapContextStore의 CAS·TTL·GC 동작을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newTestContextEnvelope() *types.ContextEnvelopeV1 {
	return &types.ContextEnvelopeV1{ContextID: "ctx-01", TraceID: "trace-01", Producer: types.ContextProducer{Service: "test", Version: "v1"}, Scope: types.ContextScope{Namespace: "keti-workload", RunID: "run-01", StageID: "decode"}}
}

// TestContextConfigMapLocation은 namespace/run/stage key의 hash 이름이 안정적인지 검증한다.
func TestContextConfigMapLocation(t *testing.T) {
	scope := types.ContextScope{Namespace: "keti-workload", RunID: "run-01", StageID: "decode"}
	namespace, first := contextConfigMapLocation(scope)
	_, second := contextConfigMapLocation(scope)
	_, different := contextConfigMapLocation(types.ContextScope{Namespace: scope.Namespace, RunID: scope.RunID, StageID: "train"})
	if namespace != scope.Namespace || first != second || first == different {
		t.Fatalf("contextConfigMapLocation() = %q, %q, %q; want stable and key-specific name", first, second, different)
	}
}

// TestConfigMapContextStoreCreateUpdateAndCAS는 ConfigMap 생성·갱신·revision 충돌을 검증한다.
func TestConfigMapContextStoreCreateUpdateAndCAS(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapContextStore(client)
	now := time.Date(2026, 9, 2, 1, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	input := newTestContextEnvelope()

	created, err := store.Put(context.Background(), input, 0)
	if err != nil {
		t.Fatalf("Put(create) error = %v", err)
	}
	if created.Revision != 1 || !created.ExpiresAt.Equal(now.Add(contextTTL)) {
		t.Fatalf("created = %#v, want revision 1 and 10-minute TTL", created)
	}
	namespace, name := contextConfigMapLocation(input.Scope)
	configMap, err := client.CoreV1().ConfigMaps(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(ConfigMap) error = %v", err)
	}
	if configMap.Labels[contextConfigMapLabelKey] != contextConfigMapLabelValue || configMap.Data[contextConfigMapDataKey] == "" {
		t.Fatalf("ConfigMap metadata/data = %#v, want context label and payload", configMap)
	}

	now = now.Add(time.Minute)
	updated, err := store.Put(context.Background(), input, 1)
	if err != nil {
		t.Fatalf("Put(update) error = %v", err)
	}
	if updated.Revision != 2 || !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("updated = %#v, want revision 2 with original created_at", updated)
	}
	if _, err := store.Put(context.Background(), input, 1); !errors.Is(err, ErrContextRevisionConflict) {
		t.Fatalf("Put(stale) error = %v, want revision conflict", err)
	} else if ContextStoreHTTPStatus(err) != 409 {
		t.Fatalf("ContextStoreHTTPStatus() = %d, want 409", ContextStoreHTTPStatus(err))
	}
	loaded, err := store.GetLatest(context.Background(), "keti-workload", "run-01", "decode")
	if err != nil || loaded.Revision != 2 {
		t.Fatalf("GetLatest() = %#v, %v; want revision 2", loaded, err)
	}
}

// TestConfigMapContextStoreCreateAndUpdateConflict은 Kubernetes 충돌을 409용 CAS 오류로 변환하는지 검증한다.
func TestConfigMapContextStoreCreateAndUpdateConflict(t *testing.T) {
	input := newTestContextEnvelope()
	createClient := k8sfake.NewSimpleClientset()
	createClient.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, "collision")
	})
	if _, err := NewConfigMapContextStore(createClient).Put(context.Background(), input, 0); !errors.Is(err, ErrContextRevisionConflict) {
		t.Fatalf("Put(create conflict) error = %v, want revision conflict", err)
	}

	updateClient := k8sfake.NewSimpleClientset()
	store := NewConfigMapContextStore(updateClient)
	if _, err := store.Put(context.Background(), input, 0); err != nil {
		t.Fatalf("Put(create) error = %v", err)
	}
	updateClient.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "collision", errors.New("resource version changed"))
	})
	if _, err := store.Put(context.Background(), input, 1); !errors.Is(err, ErrContextRevisionConflict) {
		t.Fatalf("Put(update conflict) error = %v, want revision conflict", err)
	}
}

// TestConfigMapContextStoreTTLGCAndPayloadLimit은 만료 삭제와 payload 제한을 검증한다.
func TestConfigMapContextStoreTTLGCAndPayloadLimit(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapContextStore(client)
	now := time.Date(2026, 9, 2, 1, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	input := newTestContextEnvelope()
	if _, err := store.Put(context.Background(), input, 0); err != nil {
		t.Fatalf("Put(create) error = %v", err)
	}
	now = now.Add(contextTTL)
	if _, err := store.GetLatest(context.Background(), "keti-workload", "run-01", "decode"); !errors.Is(err, ErrContextExpired) {
		t.Fatalf("GetLatest(expired) error = %v, want expired", err)
	}
	if err := store.GarbageCollect(context.Background()); err != nil {
		t.Fatalf("GarbageCollect() error = %v", err)
	}
	namespace, name := contextConfigMapLocation(input.Scope)
	if _, err := client.CoreV1().ConfigMaps(namespace).Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Get(after gc) error = %v, want not found", err)
	}

	overLimit := newTestContextEnvelope()
	overLimit.MatchResultRef = strings.Repeat("x", contextPayloadMaxBytes)
	if _, err := store.Put(context.Background(), overLimit, 0); !errors.Is(err, ErrContextPayloadTooLarge) {
		t.Fatalf("Put(over limit) error = %v, want payload limit", err)
	}
}

// Context 유효기간은 설정값이다(CONTEXT_TTL). 워크플로보다 짧으면 실행 중 Context가 만료되어 P6 CAS가 not found로 실패한다.
func TestConfigMapContextStoreConfigurableTTL(t *testing.T) {
	store := NewConfigMapContextStore(k8sfake.NewSimpleClientset(), WithContextTTL(24*time.Hour))
	now := time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	created, err := store.Put(context.Background(), newTestContextEnvelope(), 0)
	if err != nil || !created.ExpiresAt.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if def := NewConfigMapContextStore(k8sfake.NewSimpleClientset()); def.ttl != contextTTL {
		t.Fatalf("default ttl = %v want %v", def.ttl, contextTTL)
	}
}

// 만료 Context ConfigMap 삭제가 거부(예: RBAC에 configmaps delete 없음)돼도 저장은 실패하지 않는다 —
// 만료 내용을 새 revision 1로 덮어쓴다(4.82 라이브: "save execution context: delete expired context configmap"으로 마이그레이션 failed).
func TestConfigMapContextStorePutOverwritesExpiredWhenDeleteDenied(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	client.PrependReactor("delete", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "x", errors.New("no delete"))
	})
	store := NewConfigMapContextStore(client)
	now := time.Date(2026, 10, 15, 1, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	if _, err := store.Put(context.Background(), newTestContextEnvelope(), 0); err != nil {
		t.Fatalf("Put(create) error = %v", err)
	}
	now = now.Add(contextTTL + time.Second)
	saved, err := store.Put(context.Background(), newTestContextEnvelope(), 0)
	if err != nil {
		t.Fatalf("Put(expired, delete denied) error = %v, want overwrite", err)
	}
	if saved.Revision != 1 || !saved.ExpiresAt.After(now) {
		t.Fatalf("saved revision=%d expires=%v, want fresh revision 1", saved.Revision, saved.ExpiresAt)
	}
	got, err := store.GetLatest(context.Background(), "keti-workload", "run-01", "decode")
	if err != nil || got.Revision != 1 {
		t.Fatalf("GetLatest after overwrite = %v, %v", got, err)
	}
}

// GC는 한 ConfigMap 삭제가 거부돼도 나머지를 계속 정리하고, 거부는 오류로 돌려준다(주기 GC가 첫 실패에서 멈추지 않게).
func TestConfigMapContextStoreGCContinuesPastDeniedDelete(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapContextStore(client)
	now := time.Date(2026, 10, 15, 1, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	a, b := newTestContextEnvelope(), newTestContextEnvelope()
	b.Scope.StageID = "filter"
	for _, e := range []*types.ContextEnvelopeV1{a, b} {
		if _, err := store.Put(context.Background(), e, 0); err != nil {
			t.Fatalf("Put error = %v", err)
		}
	}
	_, denied := contextConfigMapLocation(a.Scope)
	client.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.DeleteAction).GetName() == denied {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, denied, errors.New("no delete"))
		}
		return false, nil, nil
	})
	now = now.Add(contextTTL)
	if err := store.GarbageCollect(context.Background()); err == nil {
		t.Fatalf("GarbageCollect() error = nil, want denied delete reported")
	}
	ns, other := contextConfigMapLocation(b.Scope)
	if _, err := client.CoreV1().ConfigMaps(ns).Get(context.Background(), other, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("other expired configmap still present (err=%v), GC stopped at first denial", err)
	}
}
