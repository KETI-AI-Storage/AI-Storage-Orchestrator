// Package controller는 StorageSnapshot과 Context 참조의 CAS 갱신을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"fmt"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
)

// StorageSnapshotService는 수집 결과를 Context의 storage_snapshot_ref에 연결한다.
type StorageSnapshotService struct {
	Store     ContextStore
	Collector metrics.StorageCollector
}

// CaptureAndUpdate는 Snapshot을 수집한 뒤 현재 Context revision을 CAS로 갱신한다.
func (s StorageSnapshotService) CaptureAndUpdate(ctx context.Context, identity metrics.StorageIdentity) (*types.StorageSnapshotV1, *types.ContextEnvelopeV1, error) {
	if s.Store == nil {
		return nil, nil, fmt.Errorf("context store is not configured")
	}
	snapshot, err := s.Collector.Collect(ctx, identity)
	if err != nil {
		return nil, nil, err
	}
	current, err := s.Store.Get(ctx, identity.ContextID)
	if err != nil {
		return nil, nil, fmt.Errorf("load context: %w", err)
	}
	if current.TraceID != identity.TraceID {
		return nil, nil, fmt.Errorf("snapshot trace_id does not match context")
	}
	updated := *current
	updated.StorageSnapshotRef = fmt.Sprintf("%s@%d", snapshot.SnapshotID, snapshot.Revision)
	saved, err := s.Store.Put(ctx, &updated, current.Revision)
	if err != nil {
		return nil, nil, fmt.Errorf("update context storage_snapshot_ref: %w", err)
	}
	return snapshot, saved, nil
}
