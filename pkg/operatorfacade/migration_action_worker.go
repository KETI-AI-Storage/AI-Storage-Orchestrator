// Package operatorfacade는 영속 Action을 처리하는 Migration worker를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-17
package operatorfacade

import (
	"context"
	"fmt"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// MigrationActionWorker는 ConfigMap에 접수된 pending/running Migration을 복구해 처리한다.
type MigrationActionWorker struct {
	Loop MigrationClosedLoop
}

// ProcessOnce는 현재 영속된 실행 중 Action을 한 차례 처리한다.
func (w MigrationActionWorker) ProcessOnce(ctx context.Context) error {
	store, ok := w.Loop.Results.(PersistentActionStore)
	if !ok {
		return fmt.Errorf("persistent action store is not configured")
	}
	results, err := store.ListInFlight(ctx)
	if err != nil {
		return err
	}
	for _, result := range results {
		plan, getErr := store.GetPlanByActionID(ctx, result.ActionID)
		if getErr != nil {
			return getErr
		}
		switch result.Status {
		case types.ActionResultPending:
			if _, runErr := w.Loop.ResumePending(ctx, plan); runErr != nil {
				return runErr
			}
		case types.ActionResultRunning:
			if _, pollErr := w.Loop.pollAndFinalize(ctx, plan, result); pollErr != nil {
				return pollErr
			}
		}
	}
	return nil
}

// Start는 설정 주기로 영속 Action을 처리하며 프로세스 재시작 복구도 같은 경로로 수행한다.
func (w MigrationActionWorker) Start(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	_ = w.ProcessOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = w.ProcessOnce(ctx)
		}
	}
}
