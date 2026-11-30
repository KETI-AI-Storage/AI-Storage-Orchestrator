// Package controller는 ContextStore 영속화와 revision CAS를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-01

package controller

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// TestFileContextStorePersistenceAndCAS는 재시작 복구와 revision 충돌을 검증한다.
func TestFileContextStorePersistenceAndCAS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contexts.json")
	store, err := NewFileContextStore(path)
	if err != nil {
		t.Fatalf("NewFileContextStore() error = %v", err)
	}
	envelope := &types.ContextEnvelopeV1{ContextID: "ctx-01", TraceID: "trace-01", Producer: types.ContextProducer{Service: "test", Version: "v1"}, Scope: types.ContextScope{Namespace: "default", RunID: "run-01", StageID: "decode"}}
	saved, err := store.Put(context.Background(), envelope, 0)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if saved.Revision != 1 {
		t.Fatalf("revision = %d, want 1", saved.Revision)
	}
	if _, err := store.Put(context.Background(), envelope, 0); !errors.Is(err, ErrContextRevisionConflict) {
		t.Fatalf("Put() error = %v, want revision conflict", err)
	}
	reopened, err := NewFileContextStore(path)
	if err != nil {
		t.Fatalf("NewFileContextStore() reopen error = %v", err)
	}
	loaded, err := reopened.GetLatest(context.Background(), "default", "run-01", "decode")
	if err != nil {
		t.Fatalf("GetLatest() error = %v", err)
	}
	if loaded.ContextID != envelope.ContextID || loaded.Revision != 1 {
		t.Fatalf("loaded = %#v, want stored context revision 1", loaded)
	}
}
