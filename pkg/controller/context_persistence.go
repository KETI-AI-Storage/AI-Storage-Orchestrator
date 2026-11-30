// Package controller는 실행 Context 영속화 기능의 주입 설정을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
)

// ContextPersistenceConfig는 Context 저장소와 기능 활성화 여부를 묶는다.
type ContextPersistenceConfig struct {
	Enabled bool
	Store   ContextStore
}

func persistExecutionContext(ctx context.Context, cfg ContextPersistenceConfig, input *types.ContextEnvelopeV1, namespace, runID, stageID string) (*types.ContextEnvelopeV1, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("context persistence is enabled but ContextStore is not configured")
	}
	envelope := executionContextEnvelope(input, namespace, runID, stageID)
	expectedRevision := int64(0)
	current, err := cfg.Store.GetLatest(ctx, envelope.Scope.Namespace, envelope.Scope.RunID, envelope.Scope.StageID)
	if err == nil {
		expectedRevision = current.Revision
		if input == nil || strings.TrimSpace(input.ContextID) == "" {
			envelope.ContextID = current.ContextID
		}
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrContextExpired) && !strings.Contains(err.Error(), "not found") {
		return nil, fmt.Errorf("load latest execution context: %w", err)
	}
	saved, err := cfg.Store.Put(ctx, envelope, expectedRevision)
	if err != nil {
		return nil, fmt.Errorf("save execution context: %w", err)
	}
	return saved, nil
}

func executionContextEnvelope(input *types.ContextEnvelopeV1, namespace, runID, stageID string) *types.ContextEnvelopeV1 {
	envelope := &types.ContextEnvelopeV1{}
	if input != nil {
		copied := *input
		envelope = &copied
	}
	if strings.TrimSpace(envelope.ContextID) == "" {
		envelope.ContextID = "ctx-" + uuid.NewString()
	}
	if strings.TrimSpace(envelope.Producer.Service) == "" {
		envelope.Producer.Service = "ai-storage-orchestrator"
	}
	if strings.TrimSpace(envelope.Producer.Version) == "" {
		envelope.Producer.Version = "v1"
	}
	envelope.Scope.Namespace = namespace
	envelope.Scope.RunID = runID
	envelope.Scope.StageID = stageID
	return envelope
}

func contextID(envelope *types.ContextEnvelopeV1) string {
	if envelope == nil {
		return ""
	}
	return envelope.ContextID
}

func contextRevision(envelope *types.ContextEnvelopeV1) int64 {
	if envelope == nil {
		return 0
	}
	return envelope.Revision
}
