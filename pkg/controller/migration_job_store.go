// Package controller는 MigrationController 실행 상태의 영속 저장 계약을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-11
package controller

import (
	"context"
	"time"

	"ai-storage-orchestrator/pkg/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// MigrationJobRecord는 프로세스 재시작 후 Migration 실행을 재구성하는 영속 상태다.
type MigrationJobRecord struct {
	ID                string                    `json:"id"`
	Request           *types.MigrationRequest   `json:"request"`
	OwnerRef          *metav1.OwnerReference    `json:"owner_ref,omitempty"`
	TargetRef         *MigrationTargetReference `json:"target_ref,omitempty"`
	Status            types.MigrationStatus     `json:"status"`
	Details           *types.MigrationDetails   `json:"details,omitempty"`
	Context           *types.ContextEnvelopeV1  `json:"context,omitempty"`
	TraceID           string                    `json:"trace_id,omitempty"`
	ActionID          string                    `json:"action_id,omitempty"`
	IdempotencyKey    string                    `json:"idempotency_key,omitempty"`
	ActionStatus      types.ActionResultStatus  `json:"action_status,omitempty"`
	BeforeSnapshotRef string                    `json:"before_snapshot_ref,omitempty"`
	AfterSnapshotRef  string                    `json:"after_snapshot_ref,omitempty"`
	CooldownKey       string                    `json:"cooldown_key,omitempty"`
	CooldownUntil     time.Time                 `json:"cooldown_until,omitempty"`
	Outbox            []types.ActionOutboxEntry `json:"outbox,omitempty"`
	StartTime         time.Time                 `json:"start_time"`
	UpdatedAt         time.Time                 `json:"updated_at"`
}

// MigrationTargetReference는 재시작 후 동일 Kubernetes 대상을 UID로 확인한다.
type MigrationTargetReference struct {
	Kind      string       `json:"kind"`
	Namespace string       `json:"namespace"`
	Name      string       `json:"name"`
	UID       k8stypes.UID `json:"uid"`
}

// MigrationJobStore는 Migration job을 ID 기준으로 저장하고 복구한다.
type MigrationJobStore interface {
	// Put은 Migration job의 최신 상태를 영속 저장한다.
	Put(ctx context.Context, record *MigrationJobRecord) error
	// Get은 migration_id에 해당하는 job을 조회한다.
	Get(ctx context.Context, migrationID string) (*MigrationJobRecord, error)
	// List는 재시작 시 복구할 모든 job을 반환한다.
	List(ctx context.Context) ([]*MigrationJobRecord, error)
}
