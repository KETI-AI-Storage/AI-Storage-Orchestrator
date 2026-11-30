// Package controller는 MatchResult Context 참조의 CAS 갱신을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"fmt"

	"ai-storage-orchestrator/pkg/types"
)

// MatchResultService는 MatchResult를 Context의 match_result_ref에 연결한다.
type MatchResultService struct{ Store ContextStore }

// UpdateContext는 MatchResult 식별자와 revision을 Context에 CAS로 기록한다.
func (s MatchResultService) UpdateContext(ctx context.Context, result *types.MatchResultV1) (*types.ContextEnvelopeV1, error) {
	if s.Store == nil || result == nil {
		return nil, fmt.Errorf("context store and match result are required")
	}
	current, err := s.Store.Get(ctx, result.ContextID)
	if err != nil {
		return nil, fmt.Errorf("load context: %w", err)
	}
	if current.TraceID != result.TraceID {
		return nil, fmt.Errorf("match result trace_id does not match context")
	}
	updated := *current
	updated.MatchResultRef = fmt.Sprintf("%s@%d", result.MatchResultID, result.Revision)
	saved, err := s.Store.Put(ctx, &updated, current.Revision)
	if err != nil {
		return nil, fmt.Errorf("update context match_result_ref: %w", err)
	}
	return saved, nil
}
