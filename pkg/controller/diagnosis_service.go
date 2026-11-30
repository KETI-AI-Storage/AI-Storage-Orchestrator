// Package controller는 StorageSnapshot 원인 진단을 Context에 CAS 기록한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	"context"
	"fmt"
)

// DiagnosisService는 Scheduler나 Operator를 호출하지 않고 Context 진단만 갱신한다.
type DiagnosisService struct {
	Store ContextStore
	Rules metrics.DiagnosisThresholds
}

// Record는 확인된 Snapshot 증거의 diagnosis를 Context revision CAS로 저장한다.
func (s DiagnosisService) Record(ctx context.Context, snapshot *types.StorageSnapshotV1, input metrics.DiagnosisInput) (*types.ContextEnvelopeV1, error) {
	if s.Store == nil {
		return nil, fmt.Errorf("context store is not configured")
	}
	if s.Rules.Version == "" {
		return nil, fmt.Errorf("diagnosis rules are not configured")
	}
	diagnosis := metrics.Diagnose(snapshot, input, s.Rules)
	current, err := s.Store.Get(ctx, snapshot.ContextID)
	if err != nil {
		return nil, err
	}
	updated := *current
	updated.Diagnosis = diagnosis
	return s.Store.Put(ctx, &updated, current.Revision)
}
