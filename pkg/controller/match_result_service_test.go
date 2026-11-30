// Package controller는 MatchResult Context CAS 충돌을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"errors"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

type conflictContextStore struct{ context *types.ContextEnvelopeV1 }

func (s conflictContextStore) Put(context.Context, *types.ContextEnvelopeV1, int64) (*types.ContextEnvelopeV1, error) {
	return nil, ErrContextRevisionConflict
}
func (s conflictContextStore) Get(context.Context, string) (*types.ContextEnvelopeV1, error) {
	copied := *s.context
	return &copied, nil
}
func (s conflictContextStore) GetLatest(context.Context, string, string, string) (*types.ContextEnvelopeV1, error) {
	return nil, errors.New("not implemented")
}

// TestUpdateContextReturnsCASConflict은 동시 Context 변경이 match_result_ref를 덮어쓰지 않는지 검증한다.
func TestUpdateContextReturnsCASConflict(t *testing.T) {
	service := MatchResultService{Store: conflictContextStore{context: &types.ContextEnvelopeV1{ContextID: "ctx-1", TraceID: "trace-1", Revision: 2}}}
	_, err := service.UpdateContext(context.Background(), &types.MatchResultV1{MatchResultID: "match-1", Revision: 1, ContextID: "ctx-1", TraceID: "trace-1"})
	if !errors.Is(err, ErrContextRevisionConflict) {
		t.Fatalf("UpdateContext() error = %v", err)
	}
}
