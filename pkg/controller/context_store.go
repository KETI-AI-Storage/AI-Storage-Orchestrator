// Package controller는 ContextEnvelope의 revision 기반 영속 저장소를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-01

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

var ErrContextRevisionConflict = errors.New("context revision conflict")

// ContextStoreHTTPStatus는 Store 오류를 Context API 응답 상태 코드로 변환한다.
func ContextStoreHTTPStatus(err error) int {
	if errors.Is(err, ErrContextRevisionConflict) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// ContextStore는 ContextEnvelope의 CAS 저장과 조회를 제공한다.
type ContextStore interface {
	Put(ctx context.Context, envelope *types.ContextEnvelopeV1, expectedRevision int64) (*types.ContextEnvelopeV1, error)
	Get(ctx context.Context, contextID string) (*types.ContextEnvelopeV1, error)
	GetLatest(ctx context.Context, namespace, runID, stageID string) (*types.ContextEnvelopeV1, error)
}

// FileContextStore는 JSON 파일에 Context를 보존해 프로세스 재시작 뒤에도 복구한다.
type FileContextStore struct {
	mu       sync.RWMutex
	filePath string
	entries  map[string]*types.ContextEnvelopeV1
}

// NewFileContextStore는 파일을 읽어 ContextStore를 생성한다.
func NewFileContextStore(filePath string) (*FileContextStore, error) {
	store := &FileContextStore{filePath: filePath, entries: make(map[string]*types.ContextEnvelopeV1)}
	if strings.TrimSpace(filePath) == "" {
		return store, nil
	}
	contents, err := os.ReadFile(filePath)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read context store: %w", err)
	}
	if err := json.Unmarshal(contents, &store.entries); err != nil {
		return nil, fmt.Errorf("decode context store: %w", err)
	}
	return store, nil
}

// Put은 expectedRevision과 일치할 때만 Context를 새 revision으로 저장한다.
func (s *FileContextStore) Put(ctx context.Context, envelope *types.ContextEnvelopeV1, expectedRevision int64) (*types.ContextEnvelopeV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if envelope == nil || strings.TrimSpace(envelope.ContextID) == "" || strings.TrimSpace(envelope.Scope.RunID) == "" || strings.TrimSpace(envelope.Scope.StageID) == "" {
		return nil, fmt.Errorf("context_id, run_id, and stage_id are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.entries[envelope.ContextID]
	actual := int64(0)
	if existing != nil {
		actual = existing.Revision
	}
	if actual != expectedRevision {
		return nil, fmt.Errorf("%w: expected=%d actual=%d", ErrContextRevisionConflict, expectedRevision, actual)
	}
	now := time.Now().UTC()
	saved := *envelope
	saved.APIVersion = "context.apollo.keti/v1"
	saved.Revision = actual + 1
	saved.UpdatedAt = now
	if existing == nil {
		saved.CreatedAt = now
	} else {
		saved.CreatedAt = existing.CreatedAt
	}
	s.entries[saved.ContextID] = &saved
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	return &saved, nil
}

// Get은 Context ID로 최신 Context를 조회한다.
func (s *FileContextStore) Get(ctx context.Context, contextID string) (*types.ContextEnvelopeV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry := s.entries[contextID]
	if entry == nil {
		return nil, os.ErrNotExist
	}
	copied := *entry
	return &copied, nil
}

// GetLatest은 run/stage 기준 최신 revision을 조회한다.
func (s *FileContextStore) GetLatest(ctx context.Context, namespace, runID, stageID string) (*types.ContextEnvelopeV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var latest *types.ContextEnvelopeV1
	for _, entry := range s.entries {
		if entry.Scope.Namespace == namespace && entry.Scope.RunID == runID && entry.Scope.StageID == stageID && (latest == nil || entry.Revision > latest.Revision) {
			copied := *entry
			latest = &copied
		}
	}
	if latest == nil {
		return nil, os.ErrNotExist
	}
	return latest, nil
}

func (s *FileContextStore) persistLocked() error {
	if strings.TrimSpace(s.filePath) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o750); err != nil {
		return fmt.Errorf("create context store directory: %w", err)
	}
	contents, err := json.Marshal(s.entries)
	if err != nil {
		return fmt.Errorf("encode context store: %w", err)
	}
	temporary := s.filePath + ".tmp"
	if err := os.WriteFile(temporary, contents, 0o600); err != nil {
		return fmt.Errorf("write context store: %w", err)
	}
	if err := os.Rename(temporary, s.filePath); err != nil {
		return fmt.Errorf("replace context store: %w", err)
	}
	return nil
}
