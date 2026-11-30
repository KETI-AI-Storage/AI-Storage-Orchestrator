// Package operatorfacade는 Migration ActionPlan의 폐쇄 루프 실행 경계를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package operatorfacade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/matching"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"
)

// logP는 trace_id + P단계 태그가 붙은 표준 실행 로그를 남긴다(apis.logP와 동일 포맷; 패키지 경계로
// 별도 정의한다).
func logP(trace, stage, format string, args ...interface{}) {
	log.Printf("trace_id=%s [%s] "+format, append([]interface{}{trace, stage}, args...)...)
}

// migrationPolicyWeights는 configs/match-weights-v1.yaml의 "migration-policy" profile과 같은 내장값이다.
// 정본은 weight 파일(matching.WeightsPath())이며, 이 값은 파일을 읽지 못할 때만 명시적 대체로 쓴다.
var migrationPolicyWeights = map[string]float64{"tier_fit": 0.20, "headroom": 0.10, "congestion": 0.20, "move_cost": 0.30, "data_locality": 0.10, "io_pattern": 0.05, "pipeline_stage": 0.05}

// migrationMatchWeights는 weight 파일의 migration-policy profile과 그 출처(파일 경로 또는 "builtin")를 반환한다.
// 파일을 못 읽으면 균등 0.25가 아니라 내장 migration-policy 값을 쓰고, source=builtin으로 드러낸다.
func migrationMatchWeights() (map[string]float64, string) {
	path := matching.WeightsPath()
	weights, err := matching.LoadWeightProfileErr(path, "migration-policy")
	if err != nil {
		log.Printf("[P3] WARNING: %v — using builtin migration-policy weights", err)
		builtin := make(map[string]float64, len(migrationPolicyWeights))
		for k, v := range migrationPolicyWeights {
			builtin[k] = v
		}
		return builtin, "builtin"
	}
	return weights, path
}

// MigrationRunner는 기존 Migration controller를 공통 Action 실행 경로에 연결한다.
type MigrationRunner interface {
	Execute(ctx context.Context, plan *types.ActionPlanV1) (string, error)
	Observe(ctx context.Context, operatorID string) (MigrationObservation, error)
}

// MigrationObservation은 Migration 실행의 종료 상태를 표현한다.
type MigrationObservation struct {
	Terminal  bool
	Succeeded bool
	TimedOut  bool
	Evidence  string
	// NewPodName은 이동된(최적화) 파드 이름이다. after 스냅샷 재수집은 이 식별자로만 한다.
	NewPodName string
	// TargetNode는 v2.13 soft reservation이 실제로 잡은 노드다(같은 랙 대체 시 plan의 목적지와 다를 수 있음).
	TargetNode string
	// WorkCaps 는 v2.13 bundle 3 item 5 이동 작업 상한 기록이다(꺼져 있으면 nil — ActionResult 에 넣지 않음).
	WorkCaps *types.WorkCapsRecord
}

// SnapshotRepository는 Action 전후 StorageSnapshot을 보존한다.
type SnapshotRepository interface {
	Put(ctx context.Context, snapshot *types.StorageSnapshotV1) error
	Get(ctx context.Context, reference string) (*types.StorageSnapshotV1, error)
	// GetLatestByTrace는 trace_id로 저장된 최신 Snapshot을 반환한다(P1 io-probe 실측을 closed loop의
	// before snapshot으로 재사용). 없으면 (nil, nil)을 반환한다.
	GetLatestByTrace(ctx context.Context, traceID string) (*types.StorageSnapshotV1, error)
}

// ActionResultStore는 idempotency key로 ActionResult를 영속 조회한다.
type ActionResultStore interface {
	GetByIdempotencyKey(ctx context.Context, key string) (*types.ActionResultV1, error)
	Put(ctx context.Context, result *types.ActionResultV1) error
}

// PersistentActionStore는 ActionPlan과 실행 중 결과의 복구 조회를 제공한다.
type PersistentActionStore interface {
	ActionResultStore
	PutPlan(ctx context.Context, plan *types.ActionPlanV1) error
	GetPlanByActionID(ctx context.Context, actionID string) (*types.ActionPlanV1, error)
	GetPlanByIdempotencyKey(ctx context.Context, key string) (*types.ActionPlanV1, error)
	GetResultByActionID(ctx context.Context, actionID string) (*types.ActionResultV1, error)
	ListInFlight(ctx context.Context) ([]*types.ActionResultV1, error)
}

type migrationCooldownStore interface {
	GetMigrationCooldown(ctx context.Context, namespace, target, cause string, now time.Time) (*types.ActionResultV1, error)
}

// MemoryActionResultStore는 단위시험과 개발 모드용 ActionResult 저장소다.
type MemoryActionResultStore struct {
	mu      sync.Mutex
	results map[string]*types.ActionResultV1
}

// FileActionResultStore는 재시작 뒤에도 ActionResult와 idempotency 기록을 복구한다.
type FileActionResultStore struct {
	mu       sync.Mutex
	filePath string
	results  map[string]*types.ActionResultV1
}

// NewFileActionResultStore는 기존 ActionResult 파일을 읽어 저장소를 생성한다.
func NewFileActionResultStore(filePath string) (*FileActionResultStore, error) {
	store := &FileActionResultStore{filePath: filePath, results: make(map[string]*types.ActionResultV1)}
	if strings.TrimSpace(filePath) == "" {
		return store, nil
	}
	contents, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read action result store: %w", err)
	}
	if err := json.Unmarshal(contents, &store.results); err != nil {
		return nil, fmt.Errorf("decode action result store: %w", err)
	}
	return store, nil
}

// GetByIdempotencyKey는 이전에 영속 저장된 ActionResult를 반환한다.
func (s *FileActionResultStore) GetByIdempotencyKey(ctx context.Context, key string) (*types.ActionResultV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneResult(s.results[key]), nil
}

// Put은 ActionResult를 원자적으로 파일에 저장한다.
func (s *FileActionResultStore) Put(ctx context.Context, result *types.ActionResultV1) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if result == nil || strings.TrimSpace(result.IdempotencyKey) == "" {
		return fmt.Errorf("action result idempotency_key is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[result.IdempotencyKey] = cloneResult(result)
	if strings.TrimSpace(s.filePath) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o750); err != nil {
		return fmt.Errorf("create action result directory: %w", err)
	}
	contents, err := json.Marshal(s.results)
	if err != nil {
		return fmt.Errorf("encode action result store: %w", err)
	}
	temporary := s.filePath + ".tmp"
	if err := os.WriteFile(temporary, contents, 0o600); err != nil {
		return fmt.Errorf("write action result store: %w", err)
	}
	if err := os.Rename(temporary, s.filePath); err != nil {
		return fmt.Errorf("replace action result store: %w", err)
	}
	return nil
}

// NewMemoryActionResultStore는 빈 ActionResult 저장소를 생성한다.
func NewMemoryActionResultStore() *MemoryActionResultStore {
	return &MemoryActionResultStore{results: make(map[string]*types.ActionResultV1)}
}

// GetByIdempotencyKey는 이전에 저장된 ActionResult를 반환한다.
func (s *MemoryActionResultStore) GetByIdempotencyKey(ctx context.Context, key string) (*types.ActionResultV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneResult(s.results[key]), nil
}

func (s *MemoryActionResultStore) GetMigrationCooldown(ctx context.Context, namespace, target, cause string, now time.Time) (*types.ActionResultV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := migrationCooldownKey(namespace, target, cause)
	for _, result := range s.results {
		if result.CooldownKey == key && result.CooldownUntil.After(now) {
			return cloneResult(result), nil
		}
	}
	return nil, nil
}

// ListWorkloadMoves 는 워크로드 키가 같은 결과를 반환한다(안티 진동).
func (s *MemoryActionResultStore) ListWorkloadMoves(ctx context.Context, namespace, workloadKey string) ([]*types.ActionResultV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*types.ActionResultV1, 0)
	for _, result := range s.results {
		if result.WorkloadKey == workloadKey && result.Target.Namespace == namespace {
			out = append(out, cloneResult(result))
		}
	}
	return out, nil
}

// Put은 ActionResult를 idempotency key 기준으로 저장한다.
func (s *MemoryActionResultStore) Put(ctx context.Context, result *types.ActionResultV1) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if result == nil || strings.TrimSpace(result.IdempotencyKey) == "" {
		return fmt.Errorf("action result idempotency_key is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[result.IdempotencyKey] = cloneResult(result)
	return nil
}

// MemorySnapshotRepository는 단위시험과 개발 모드용 Snapshot 저장소다.
type MemorySnapshotRepository struct {
	mu        sync.Mutex
	Snapshots map[string]*types.StorageSnapshotV1
}

// Put은 Snapshot ID와 revision으로 StorageSnapshot을 보존한다.
func (s *MemorySnapshotRepository) Put(ctx context.Context, snapshot *types.StorageSnapshotV1) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if snapshot == nil {
		return fmt.Errorf("storage snapshot is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Snapshots == nil {
		s.Snapshots = make(map[string]*types.StorageSnapshotV1)
	}
	copied := *snapshot
	s.Snapshots[snapshotReference(snapshot)] = &copied
	return nil
}

// Get은 reference에 해당하는 Snapshot을 반환한다.
func (s *MemorySnapshotRepository) Get(ctx context.Context, reference string) (*types.StorageSnapshotV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.Snapshots[reference]
	if snapshot == nil {
		return nil, fmt.Errorf("storage snapshot not found: %s", reference)
	}
	copied := *snapshot
	return &copied, nil
}

// GetLatestByTrace는 trace_id에 해당하는 Snapshot 중 CollectedAt이 가장 최신인 것을 반환한다
// (테스트/개발 모드용). 일치하는 항목이 없으면 (nil, nil)을 반환한다.
func (s *MemorySnapshotRepository) GetLatestByTrace(ctx context.Context, traceID string) (*types.StorageSnapshotV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var latest *types.StorageSnapshotV1
	for _, snapshot := range s.Snapshots {
		if snapshot.TraceID != traceID {
			continue
		}
		if latest == nil || snapshot.CollectedAt.After(latest.CollectedAt) {
			copied := *snapshot
			latest = &copied
		}
	}
	return latest, nil
}

// MigrationClosedLoop은 Migration만 실제 실행 후보로 취급하는 공통 실행 서비스다.
type MigrationClosedLoop struct {
	Enabled         func() bool
	ContextStore    controller.ContextStore
	Collector       metrics.StorageCollector
	Snapshots       SnapshotRepository
	Results         ActionResultStore
	Runner          MigrationRunner
	Now             func() time.Time
	Cooldown        time.Duration
	PollingInterval time.Duration
	Deadline        time.Duration
	EffectRules     EffectRules
	// FeedbackEndpoints 는 outbox 목적지별 endpoint 다. 설정되지 않은 목적지는 outbox 를 만들지 않고
	// result["feedback"][목적지]="not_configured" 로 남긴다(받을 곳 없이 5회 실패 후 dead-letter 방지).
	// nil 이면(주입 안 함) 기존처럼 모든 목적지에 outbox 를 만든다.
	FeedbackEndpoints FeedbackEndpoints
	// DiagnosisRules는 [P7] 진단 임계값이다. Version이 비어있으면
	// metrics.DefaultDiagnosisThresholds()로 대체된다.
	DiagnosisRules metrics.DiagnosisThresholds
	Coordinator    *MigrationResultCoordinator
	// Nodes는 [P3] Match 후보의 tier·자원 실측 소스다. nil이거나 실패하면 후보 이름만으로 진행(해당 요소 unavailable).
	Nodes MatchNodeSource
	// InefficiencyRules는 [P7] 4대 원인 판정 규칙이다. 있으면 판정 결과로 [P3] 가중치 프로필을 자동 선택한다.
	InefficiencyRules *metrics.InefficiencyRules
	// TierMapping은 요구·후보 티어를 실증 2티어로 축약하는 규칙이다.
	TierMapping *tier.Mapping
	// AfterSnapshotWait는 [P6] 효과 판정용 after 값(이동된 파드의 첫 전체 구간)을 기다리는 최대 시간이다.
	AfterSnapshotWait time.Duration
	// v2.12: CPU/MEMORY 원인 판정용 실측 사용량(metrics.k8s.io). nil 이면 해당 판정은 UNKNOWN(사유).
	Usage UsageReader
	// v2.13 item 6: 워크로드 처리율(insight-trace 진행 읽기). nil 이면 진행은 파드 CPU 대리 지표(사유 기록).
	Progress ProgressReader
	// v2.12: DEGRADED 뒤 소스 노드로 1회 역이동. ReturnCheck 는 용량·마운트 확인.
	RollbackEnabled bool
	ReturnCheck     ReturnChecker
	// v2.12 안티 진동(워크로드=trace 단위): 최소 체류, 되돌아가기 금지 구간, 롤백 뒤 동결. 0 이면 기본값.
	MinDwell         time.Duration
	NoMoveBackWindow time.Duration
	FreezeWindow     time.Duration
	// v2.13 보고서 효과 판정(300초 재측정·±2×SE·비교군). nil 이면 legacy(첫 전체 구간, %p).
	Report *ReportRule
	// ControlNodes 는 비교군 후보 노드(Ready) 이름이다. 소스·목적지는 뺀다. nil·빈 목록이면 비교군 없음.
	ControlNodes func(ctx context.Context) ([]string, error)
	// StorageDiagEffect 는 queue_contention 원인 이동의 storage_wait_ratio 전후 판정이다. 영값이면 꺼짐.
	StorageDiagEffect StorageDiagEffectConfig
}

// snapshotHistory는 같은 trace의 스냅샷 목록 조회(선택 인터페이스)다.
type snapshotHistory interface {
	ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
}

// MigrationResultCoordinator는 polling과 Controller 복구의 동시 종료 갱신을 직렬화한다.
type MigrationResultCoordinator struct {
	mu sync.Mutex
}

type migrationActionResultRecorder interface {
	RecordActionResult(ctx context.Context, operatorID string, result *types.ActionResultV1) error
}

// Execute는 feature flag가 켜진 경우에만 Migration을 실행하고 전후 Snapshot과 결과를 저장한다.
func (s MigrationClosedLoop) Execute(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error) {
	return s.execute(ctx, plan, false)
}

// ResumePending은 영속 접수된 pending Migration을 실행한다.
func (s MigrationClosedLoop) ResumePending(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error) {
	return s.execute(ctx, plan, true)
}

func (s MigrationClosedLoop) execute(ctx context.Context, plan *types.ActionPlanV1, resumePending bool) (*types.ActionResultV1, error) {
	if err := validateMigrationPlan(plan); err != nil {
		return nil, err
	}
	if s.Results == nil || s.ContextStore == nil || s.Snapshots == nil {
		return nil, fmt.Errorf("migration closed loop dependencies are not configured")
	}
	if previous, err := s.Results.GetByIdempotencyKey(ctx, plan.IdempotencyKey); err != nil {
		return nil, err
	} else if previous != nil && !resumePending {
		return previous, nil
	}
	if line := triggerLogLine(plan); line != "" {
		logP(plan.TraceID, "P7", "%s", line)
	}
	startedAt := s.now()
	if cooldowns, ok := s.Results.(migrationCooldownStore); ok {
		previous, err := cooldowns.GetMigrationCooldown(ctx, plan.Target.Namespace, plan.Target.Name, stringParameter(plan.Parameters, "cause"), startedAt)
		if err != nil {
			return nil, err
		}
		if previous != nil {
			return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultCooldown, DryRun: true, CooldownKey: previous.CooldownKey, CooldownUntil: previous.CooldownUntil, StartedAt: startedAt, CompletedAt: startedAt, Evidence: []string{"migration cooldown is active; execution skipped"}})
		}
	}
	if reason, err := s.oscillationGuard(ctx, plan, startedAt); err != nil {
		return nil, err
	} else if reason != "" {
		logP(plan.TraceID, "P6", "migration skipped by anti-oscillation: %s", reason)
		return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultCooldown, DryRun: true, WorkloadKey: workloadKey(plan), StartedAt: startedAt, CompletedAt: startedAt, Evidence: []string{"anti-oscillation: " + reason}})
	}
	if store, ok := s.Results.(PersistentActionStore); ok {
		if err := store.PutPlan(ctx, plan); err != nil {
			return nil, err
		}
	}
	before, err := s.beforeSnapshot(ctx, plan)
	if err != nil {
		return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultFailed, Error: err.Error(), RollbackRequired: false, StartedAt: startedAt, CompletedAt: s.now(), Evidence: []string{"before snapshot capture failed"}})
	}
	plan.BeforeSnapshotRef = snapshotReference(before)
	if err := s.updateContextSnapshot(ctx, plan, plan.BeforeSnapshotRef); err != nil {
		return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultFailed, BeforeSnapshotRef: plan.BeforeSnapshotRef, Error: err.Error(), StartedAt: startedAt, CompletedAt: s.now(), Evidence: []string{"context CAS update failed before migration"}})
	}
	logP(plan.TraceID, "P2", "context updated context_id=%s revision=%d storage_snapshot_ref=%s", plan.ContextID, plan.ContextRevision, plan.BeforeSnapshotRef)
	s.runMatch(ctx, plan, before)
	s.runDiagnosis(ctx, plan, before)
	s.captureBeforeUsage(ctx, plan)
	if store, ok := s.Results.(PersistentActionStore); ok {
		if err := store.PutPlan(ctx, plan); err != nil {
			return nil, err
		}
	}
	if !s.enabled() {
		return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultExecutionDisabled, DryRun: true, BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: startedAt, CompletedAt: s.now(), Evidence: []string{"migration execution disabled; dry-run completed"}})
	}
	if s.Runner == nil {
		return s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultFailed, BeforeSnapshotRef: plan.BeforeSnapshotRef, Error: "migration runner is not configured", StartedAt: startedAt, CompletedAt: s.now(), Evidence: []string{"migration execution failed"}})
	}
	operatorID, err := s.Runner.Execute(ctx, plan)
	if err != nil {
		running := &types.ActionResultV1{BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: startedAt}
		return s.finalizeObserved(ctx, plan, running, MigrationObservation{Terminal: true, Evidence: err.Error()}, types.ActionResultFailed)
	}
	// 여기서의 조회 오류는 종결을 막지 않는다 — running 저장은 저장소가 종료 결과를 덮지 않게 막고,
	// 실제 종결 직전(finalizeObserved)에 다시 fail-closed 로 확인한다.
	if terminal, ok, readErr := s.persistedTerminalResult(ctx, plan.ActionID); readErr != nil {
		logP(plan.TraceID, "P6", "terminal check before polling unavailable (re-checked before finalizing): %v", readErr)
	} else if ok {
		return terminal, nil
	}
	running, err := s.persist(ctx, plan, &types.ActionResultV1{Status: types.ActionResultRunning, OperatorID: operatorID, BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: startedAt, Evidence: []string{"migration polling started"}})
	if err != nil {
		return nil, err
	}
	return s.pollAndFinalize(ctx, plan, running)
}

func pendingResultFor(plan *types.ActionPlanV1, acceptedAt time.Time) *types.ActionResultV1 {
	result := &types.ActionResultV1{
		ActionID: plan.ActionID, APIVersion: types.ActionAPIVersionV1, ActionType: plan.ActionType,
		Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision,
		IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultPending, Result: map[string]interface{}{},
		Evidence: []string{"migration action accepted for durable processing"}, StartedAt: acceptedAt,
	}
	recordTriggerEvidence(plan, result)
	return result
}

// Recover는 ConfigMap에 남은 실행 중 Migration을 다시 읽어 polling을 재개한다.
func (s MigrationClosedLoop) Recover(ctx context.Context) error {
	store, ok := s.Results.(PersistentActionStore)
	if !ok {
		return fmt.Errorf("persistent action store is not configured")
	}
	if s.Runner == nil {
		return fmt.Errorf("migration runner is not configured")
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
		if _, pollErr := s.pollAndFinalize(ctx, plan, result); pollErr != nil {
			return pollErr
		}
	}
	return nil
}

func (s MigrationClosedLoop) pollAndFinalize(ctx context.Context, plan *types.ActionPlanV1, running *types.ActionResultV1) (*types.ActionResultV1, error) {
	deadline := s.Deadline
	if deadline <= 0 {
		deadline = 5 * time.Minute
	}
	// 효과 구간 대기 중 재시작돼도 성공한 이동을 timed_out 으로 끊지 않도록 그 대기를 예산에 넣는다. 판정 대상이 아니면 0.
	deadline += s.storageEffectBudget(plan)
	if !running.StartedAt.IsZero() {
		deadline -= s.now().Sub(running.StartedAt)
		if deadline <= 0 {
			return s.finalizeObserved(context.WithoutCancel(ctx), plan, running, MigrationObservation{Terminal: true, TimedOut: true, Evidence: "migration polling deadline exceeded"}, types.ActionResultTimedOut)
		}
	}
	interval := s.PollingInterval
	if interval <= 0 {
		interval = time.Second
	}
	pollCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	var lastError error
	for {
		observation, err := s.Runner.Observe(pollCtx, running.OperatorID)
		if err == nil && observation.Succeeded {
			return s.finalizeObserved(pollCtx, plan, running, observation, types.ActionResultSucceeded)
		}
		if err == nil && observation.Terminal {
			return s.finalizeObserved(pollCtx, plan, running, observation, types.ActionResultFailed)
		}
		if err == nil && observation.TimedOut {
			lastError = fmt.Errorf("migration observation timed out")
		} else if err != nil {
			lastError = err
		}
		select {
		case <-pollCtx.Done():
			reason := "migration polling deadline exceeded"
			if lastError != nil {
				reason += ": " + lastError.Error()
			}
			return s.finalizeObserved(context.WithoutCancel(ctx), plan, running, MigrationObservation{Terminal: true, TimedOut: true, Evidence: reason}, types.ActionResultTimedOut)
		case <-time.After(interval):
		}
	}
}

// finalizeObserved 는 관측된 종료를 한 번만 종결한다. 관측은 이미 일어났으므로 종결(종료 여부 확인·판정·저장)은
// 호출자의 polling deadline 에 묶이지 않는다(context.WithoutCancel) — 잠금을 기다리는 사이 pollCtx 가 만료되어
// 종료 여부 조회가 실패하고 "종료 아님"으로 오인해 두 번째 종결을 하던 결함(v2.13.0-rc12 [P6] 중복) 수정.
// 종료 여부를 읽지 못하면(not-found 외 오류) 종결하지 않고 오류를 돌려준다(fail-closed).
func (s MigrationClosedLoop) finalizeObserved(ctx context.Context, plan *types.ActionPlanV1, running *types.ActionResultV1, observation MigrationObservation, status types.ActionResultStatus) (*types.ActionResultV1, error) {
	ctx = context.WithoutCancel(ctx)
	if s.Coordinator != nil {
		s.Coordinator.mu.Lock()
		defer s.Coordinator.mu.Unlock()
	}
	terminal, ok, err := s.persistedTerminalResult(ctx, plan.ActionID)
	if err != nil {
		logP(plan.TraceID, "P6", "finalize skipped: terminal check for action %s failed: %v", plan.ActionID, err)
		return nil, fmt.Errorf("terminal check for action %s: %w", plan.ActionID, err)
	}
	if ok {
		return terminal, nil
	}
	if status == types.ActionResultSucceeded {
		return s.finalizeSuccess(ctx, plan, running, observation)
	}
	return s.finalizeFailure(ctx, plan, running, observation, status)
}

// attachWorkCaps 는 이동 작업 상한 기록을 ActionResult.result["work_caps"] 에 싣는다(없으면 그대로).
func attachWorkCaps(result *types.ActionResultV1, observation MigrationObservation) {
	if result == nil || observation.WorkCaps == nil {
		return
	}
	if result.Result == nil {
		result.Result = map[string]interface{}{}
	}
	result.Result["work_caps"] = observation.WorkCaps.Clone()
}

// ReconcileMigrationResult는 Controller가 복구한 종료 상태를 ActionResult와 outbox에 반영한다.
func (s *MigrationClosedLoop) ReconcileMigrationResult(ctx context.Context, actionID, migrationID string, status types.MigrationStatus, message, newPodName string) error {
	if s == nil {
		return fmt.Errorf("migration closed loop is nil")
	}
	store, ok := s.Results.(PersistentActionStore)
	if !ok {
		return fmt.Errorf("persistent action store is not configured")
	}
	plan, err := store.GetPlanByActionID(ctx, actionID)
	if err != nil {
		return err
	}
	running, getErr := store.GetResultByActionID(ctx, actionID)
	if getErr != nil && !errors.Is(getErr, ErrActionResultNotFound) {
		// 종료 여부를 모르면 종결하지 않는다(fail-closed) — 컨트롤러가 다음 복구 때 다시 반영한다.
		return fmt.Errorf("read action result %s: %w", actionID, getErr)
	}
	if getErr != nil {
		running = &types.ActionResultV1{ActionID: actionID, OperatorID: migrationID, Status: types.ActionResultRunning, StartedAt: s.now(), BeforeSnapshotRef: plan.BeforeSnapshotRef}
	}
	if running.OperatorID == "" {
		running.OperatorID = migrationID
	}
	if executedTerminal(running.Status) {
		if recorder, ok := s.Runner.(migrationActionResultRecorder); ok {
			return recorder.RecordActionResult(ctx, migrationID, running)
		}
		return nil
	}
	observation := MigrationObservation{Terminal: true, Evidence: message, NewPodName: newPodName}
	resultStatus := types.ActionResultFailed
	if status == types.MigrationStatusCompleted {
		observation.Succeeded = true
		resultStatus = types.ActionResultSucceeded
	} else if strings.Contains(strings.ToLower(message), "timeout") || strings.Contains(strings.ToLower(message), "deadline") {
		resultStatus = types.ActionResultTimedOut
	}
	_, err = s.finalizeObserved(context.WithoutCancel(ctx), plan, running, observation, resultStatus)
	return err
}

// persistedTerminalResult 는 저장된 종료 결과를 돌려준다. ErrActionResultNotFound 는 "종료 아님"이고,
// 그 밖의 조회 오류는 err 로 돌려준다(종료 여부를 모름 — 호출자가 종결하지 않는다).
func (s MigrationClosedLoop) persistedTerminalResult(ctx context.Context, actionID string) (*types.ActionResultV1, bool, error) {
	store, ok := s.Results.(PersistentActionStore)
	if !ok || actionID == "" {
		return nil, false, nil
	}
	result, err := store.GetResultByActionID(ctx, actionID)
	if errors.Is(err, ErrActionResultNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if result == nil || !executedTerminal(result.Status) {
		return nil, false, nil
	}
	return result, true, nil
}

func (s MigrationClosedLoop) finalizeSuccess(ctx context.Context, plan *types.ActionPlanV1, running *types.ActionResultV1, observation MigrationObservation) (*types.ActionResultV1, error) {
	// 이동은 이미 일어났다 — 판정 대기 뒤 Context 갱신·결과 저장이 polling deadline 으로 끊기면 안 된다.
	ctx = context.WithoutCancel(ctx)
	movedAt := s.now()
	if reserved := strings.TrimSpace(observation.TargetNode); reserved != "" && reserved != strings.TrimSpace(plan.Target.NodeName) {
		// v2.13 2PC: 같은 랙 대체로 목적지가 바뀌었으면 after 스냅샷·결과는 실제 노드 기준이다.
		logP(plan.TraceID, "2PC", "destination changed by same-rack fallback planned=%s reserved=%s (P6 judged on the reserved node)", plan.Target.NodeName, reserved)
		plan.Target.NodeName = reserved
	}
	if observation.NewPodName != "" {
		if plan.Parameters == nil {
			plan.Parameters = map[string]interface{}{}
		}
		plan.Parameters[migratedPodParam] = observation.NewPodName
	}
	before, err := s.Snapshots.Get(ctx, plan.BeforeSnapshotRef)
	if err != nil {
		return s.persist(ctx, plan, terminalResult(plan, running, types.ActionResultFailed, err.Error(), "before snapshot recovery failed"))
	}
	// 판정 대기는 polling deadline 과 별개다(이동이 deadline 근처에 끝나도 after 구간을 기다린다).
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.waitBudget()+s.storageEffectBudget(plan)+time.Minute)
	defer cancel()
	effect := s.judgeEffect(waitCtx, plan, running.StartedAt, movedAt)

	result := terminalResult(plan, running, types.ActionResultSucceeded, "", observation.Evidence)
	attachWorkCaps(result, observation)
	// 컨텍스트에는 이동된 파드의 최신 스냅샷을 연결한다(없으면 증거만 남김 — 판정과 별개).
	if after, afterErr := s.afterSnapshotWait(waitCtx, plan, before, 0); afterErr != nil {
		result.Evidence = append(result.Evidence, "after snapshot for context unavailable: "+afterErr.Error())
	} else {
		afterRef := snapshotReference(after)
		plan.AfterSnapshotRef = afterRef
		if err := s.updateContextSnapshot(ctx, plan, afterRef); err != nil {
			failed := terminalResult(plan, running, types.ActionResultFailed, err.Error(), "context CAS update failed after migration")
			failed.AfterSnapshotRef = afterRef
			return s.persist(ctx, plan, failed)
		}
		result.AfterSnapshotRef = afterRef
	}
	result.Effect = effect
	if effect.Classification == "UNKNOWN" {
		result.Verification = types.VerificationUnverified
		result.VerificationReason = effect.Reason
		if result.VerificationReason == "" {
			result.VerificationReason = "전/후 실측에서 효과 판정 지표를 얻지 못함"
		}
	} else {
		result.Verification = types.VerificationVerified
	}
	if s.storageEffectApplies(plan) {
		// queue_contention 원인 이동은 storage_wait_ratio 전후로 검증한다. 효과 분류와 롤백 판단은 기존 경로를 유지한다.
		s.applyStorageWaitEffect(waitCtx, plan, movedAt, result)
	}
	result.WorkloadKey = workloadKey(plan)
	result.MovedFrom, result.MovedTo = sourceNode(plan), plan.Target.NodeName
	result.CooldownKey = migrationCooldownKey(plan.Target.Namespace, plan.Target.Name, stringParameter(plan.Parameters, "cause"))
	result.CooldownUntil = s.now().Add(s.cooldown())
	if isRollbackPlan(plan) {
		result.RollbackOf = stringParameter(plan.Parameters, paramRollbackOf)
		persisted, err := s.persist(ctx, plan, result)
		if err == nil {
			s.completeRollback(ctx, plan, persisted)
		}
		return persisted, err
	}
	if effect.Classification == "DEGRADED" {
		s.decideRollback(ctx, plan, result)
	}
	return s.persist(ctx, plan, result)
}

func (s MigrationClosedLoop) finalizeFailure(ctx context.Context, plan *types.ActionPlanV1, running *types.ActionResultV1, observation MigrationObservation, status types.ActionResultStatus) (*types.ActionResultV1, error) {
	evidence := "migration failed; rollback evaluation required"
	if status == types.ActionResultTimedOut {
		evidence = "migration timeout; rollback evaluation required"
	}
	result := terminalResult(plan, running, status, observation.Evidence, evidence)
	attachWorkCaps(result, observation)
	var priorBefore *types.StorageSnapshotV1
	if s.Snapshots != nil && plan.BeforeSnapshotRef != "" {
		priorBefore, _ = s.Snapshots.Get(ctx, plan.BeforeSnapshotRef)
	}
	after, err := s.afterSnapshotWait(ctx, plan, priorBefore, 0)
	if err != nil {
		result.Evidence = append(result.Evidence, "terminal snapshot unavailable: "+err.Error())
	} else {
		plan.AfterSnapshotRef = snapshotReference(after)
		result.AfterSnapshotRef = plan.AfterSnapshotRef
		if updateErr := s.updateContextSnapshot(ctx, plan, plan.AfterSnapshotRef); updateErr != nil {
			result.Evidence = append(result.Evidence, "terminal snapshot context update failed: "+updateErr.Error())
		}
	}
	if isRollbackPlan(plan) {
		result.RollbackOf = stringParameter(plan.Parameters, paramRollbackOf)
		persisted, err := s.persist(ctx, plan, result)
		if err == nil {
			s.completeRollback(ctx, plan, persisted)
		}
		return persisted, err
	}
	return s.persist(ctx, plan, result)
}

// beforeSnapshot은 [P1] io-probe가 이미 보고한 최신 실측 StorageSnapshot을 trace_id로 우선
// 조회하고, 없으면 기존 Collector 기반 capture로 대체한다.
func (s MigrationClosedLoop) beforeSnapshot(ctx context.Context, plan *types.ActionPlanV1) (*types.StorageSnapshotV1, error) {
	if strings.TrimSpace(plan.TraceID) != "" && s.Snapshots != nil {
		if snapshot, err := s.Snapshots.GetLatestByTrace(ctx, plan.TraceID); err == nil && snapshot != nil {
			return snapshot, nil
		}
	}
	return s.capture(ctx, plan, sourceNode(plan))
}

// afterSnapshot은 마이그레이션 후 스냅샷을 구한다(값 날조 없음).
// 같은 trace의 스냅샷 중 대상 노드(target_node)에서 before 이후에 수집된 최신 것을 쓴다 — 원본 파드가
// 종료하며 올린 마지막 구간(소스 노드)이나 before 자신을 after로 오인하지 않기 위함이다.
// AfterSnapshotWait>0이면 새 파드의 첫 구간이 올라올 때까지 PollingInterval 간격으로 기다린다.
// 찾지 못하면 대상 노드를 새로 capture한다.
func (s MigrationClosedLoop) afterSnapshot(ctx context.Context, plan *types.ActionPlanV1, before *types.StorageSnapshotV1) (*types.StorageSnapshotV1, error) {
	return s.afterSnapshotWait(ctx, plan, before, s.AfterSnapshotWait)
}

func (s MigrationClosedLoop) afterSnapshotWait(ctx context.Context, plan *types.ActionPlanV1, before *types.StorageSnapshotV1, wait time.Duration) (*types.StorageSnapshotV1, error) {
	exclude := ""
	var since time.Time
	if before != nil {
		exclude, since = before.SnapshotID, before.CollectedAt
	}
	target := strings.TrimSpace(plan.Target.NodeName)
	if strings.TrimSpace(plan.TraceID) != "" && s.Snapshots != nil {
		if hs, ok := s.Snapshots.(snapshotHistory); ok {
			deadline := s.now().Add(wait)
			for {
				hist, err := hs.ListByTrace(ctx, plan.TraceID)
				if err == nil {
					var best *types.StorageSnapshotV1
					for _, h := range hist {
						if h == nil || h.SnapshotID == exclude || (!since.IsZero() && !h.CollectedAt.After(since)) || (target != "" && h.Node != target) {
							continue
						}
						// 이동된 파드를 알면 그 파드의 스냅샷만 쓴다(같은 노드의 다른 파드 값 혼입 방지).
						if migrated := stringParameter(plan.Parameters, migratedPodParam); migrated != "" && !snapshotOfPod(h, plan.Target.Namespace, migrated, "") {
							continue
						}
						if best == nil || h.CollectedAt.After(best.CollectedAt) {
							best = h
						}
					}
					if best != nil {
						return best, nil
					}
				}
				if wait <= 0 || !s.now().Before(deadline) || ctx.Err() != nil {
					break
				}
				interval := s.PollingInterval
				if interval <= 0 {
					interval = time.Second
				}
				select {
				case <-ctx.Done():
				case <-time.After(interval):
				}
			}
			logP(plan.TraceID, "P6", "after snapshot from migrated pod on %s not found within %s; capturing migrated pod on target node", target, wait)
		} else if snapshot, err := s.Snapshots.GetLatestByTrace(ctx, plan.TraceID); err == nil && snapshot != nil && snapshot.SnapshotID != exclude {
			return snapshot, nil
		}
	}
	return s.capture(ctx, plan, target)
}

// diagnosisInputFromPlan은 plan 파라미터에서 확인 가능한 외부 진단 증거(tier)만 채운다.
// current_tier/required_tier가 있으면 tier-mismatch 판정을 돕는다. data_locality/stage_transfer는
// closed loop에 실측 증거가 없으므로 채우지 않는다(날조 금지 — 8종 snapshot 기반 원인은 P7이 담당).
func diagnosisInputFromPlan(plan *types.ActionPlanV1) metrics.DiagnosisInput {
	if plan == nil {
		return metrics.DiagnosisInput{}
	}
	return metrics.DiagnosisInput{
		CurrentTier:     stringParameter(plan.Parameters, "current_tier"),
		RecommendedTier: stringParameter(plan.Parameters, "required_tier"),
	}
}

// snapshotIDFromRef는 "<id>@<rev>" 형식 참조에서 SnapshotID만 추출한다.
func snapshotIDFromRef(ref string) string {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[:i]
	}
	return ref
}

// runMatch는 [P3] Match를 best-effort로 실행한다: 실패해도 Migration 실행 자체(성공/실패 판정)에는
// 영향을 주지 않는다. 실측 불가 component는 matching.Engine이 unavailable로 두고 점수에서 제외한다.
func (s MigrationClosedLoop) runMatch(ctx context.Context, plan *types.ActionPlanV1, before *types.StorageSnapshotV1) {
	current, err := s.ContextStore.Get(ctx, plan.ContextID)
	if err != nil {
		logP(plan.TraceID, "P3", "match skipped: context unavailable: %v", err)
		return
	}
	// [P7]→[P3]: 4대 원인 판정 결과로 가중치 프로필을 고르고 Match 입력을 보강한다.
	var hist []*types.StorageSnapshotV1
	if hs, ok := s.Snapshots.(snapshotHistory); ok && hs != nil {
		hist, _ = hs.ListByTrace(ctx, plan.TraceID)
	}
	sel, selErr := matching.LoadSelection(matching.WeightsPath())
	if selErr != nil {
		logP(plan.TraceID, "P3", "profile selection rules unavailable: %v", selErr)
	}
	p7 := P7MatchContext(plan, before, hist, liveRules(s.InefficiencyRules), sel, liveMapping(s.TierMapping), "migration-policy")
	if p7.Report != nil {
		for _, j := range p7.Report.Causes {
			logP(plan.TraceID, "P7", "cause=%s verdict=%s missing=%s reason=%s", j.Cause, j.Verdict, strings.Join(j.MissingInputs, ","), j.Reason)
		}
	}
	weights, weightsSource := s.profileWeights(p7.Profile)
	logP(plan.TraceID, "P3", "match weights profile=%s source=%s %s", p7.Profile, weightsSource, weightsString(weights))
	in := p7.Apply(s.matchInput(ctx, plan, before, current))
	result := matching.Engine{Weights: weights, Params: matching.ScoringParamsOrDefault(matching.WeightsPath())}.Score(in)
	for _, line := range MatchLogLines(result) {
		logP(plan.TraceID, "P3", "%s", line)
	}
	updated, err := (controller.MatchResultService{Store: s.ContextStore}).UpdateContext(ctx, result)
	if err != nil {
		logP(plan.TraceID, "P3", "match computed but context update failed: %v", err)
		return
	}
	plan.ContextRevision = updated.Revision
	logP(plan.TraceID, "P3", "match selected node=%s tier=%s score=%s", result.RecommendedNode, result.RecommendedTier, matchScoreEvidence(result))
}

// profileWeights는 선택된 프로필의 가중치를 파일에서 읽는다. migration-policy를 못 읽으면 내장값(source=builtin).
func (s MigrationClosedLoop) profileWeights(profile string) (map[string]float64, string) {
	if profile == "" || profile == "migration-policy" {
		return migrationMatchWeights()
	}
	path := matching.WeightsPath()
	w, err := matching.LoadWeightProfileErr(path, profile)
	if err != nil {
		log.Printf("[P3] WARNING: %v — using migration-policy weights", err)
		return migrationMatchWeights()
	}
	return w, path
}

func weightsString(w map[string]float64) string {
	var parts []string
	for _, k := range matching.ComponentNames {
		parts = append(parts, fmt.Sprintf("%s=%.2f", k, w[k]))
	}
	return strings.Join(parts, " ")
}

// matchInput은 [P3] Match 입력을 만든다. Nodes 소스가 있으면 후보 노드의 tier·자원 실측을 싣고,
// 없거나 실패하면 후보 이름만 싣는다(해당 component는 matching.Engine이 unavailable로 제외).
func (s MigrationClosedLoop) matchInput(ctx context.Context, plan *types.ActionPlanV1, before *types.StorageSnapshotV1, current *types.ContextEnvelopeV1) matching.Input {
	in := matching.Input{
		Context:      current,
		Snapshot:     before,
		Nodes:        matchCandidateNodes(plan),
		RequiredTier: stringParameter(plan.Parameters, "required_tier"),
	}
	if s.Nodes == nil || len(in.Nodes) == 0 {
		return in
	}
	names := make([]string, 0, len(in.Nodes))
	for _, n := range in.Nodes {
		names = append(names, n.Node)
	}
	caps, res, err := s.Nodes.MatchNodes(ctx, names)
	if err != nil {
		logP(plan.TraceID, "P3", "match node inputs unavailable (tier/headroom degraded): %v", err)
		return in
	}
	in.Nodes, in.NodeResources = caps, res
	for i, c := range caps {
		if i < len(res) {
			logP(plan.TraceID, "P3", "match candidate node=%s tiers=%v cpu=%.2f/%.2f mem=%.0fMi/%.0fMi required_tier=%q",
				c.Node, c.Tiers, res[i].RequestedCPU, res[i].AllocatableCPU, res[i].RequestedMemMi, res[i].AllocatableMemMi, in.RequiredTier)
		}
	}
	return in
}

// runDiagnosis는 [P7] 진단을 best-effort로 실행한다: 실패해도 Migration 실행 자체에는 영향을 주지
// 않는다. 확인 가능한 증거가 없으면 metrics.Diagnose가 "unknown/INSUFFICIENT_EVIDENCE"를 정직하게
// 반환하며, 원인을 임의로 지어내지 않는다.
func (s MigrationClosedLoop) runDiagnosis(ctx context.Context, plan *types.ActionPlanV1, before *types.StorageSnapshotV1) {
	if before == nil {
		logP(plan.TraceID, "P7", "diagnosis skipped: before snapshot unavailable")
		return
	}
	service := controller.DiagnosisService{Store: s.ContextStore, Rules: s.diagnosisRules()}
	updated, err := service.Record(ctx, before, diagnosisInputFromPlan(plan))
	if err != nil {
		logP(plan.TraceID, "P7", "diagnostic snapshot(8-series) consulted but recording failed: %v", err)
		return
	}
	plan.ContextRevision = updated.Revision
	cause, reason := "unknown", ""
	if updated.Diagnosis != nil {
		cause, reason = updated.Diagnosis.PrimaryCause, updated.Diagnosis.ReasonCode
	}
	logP(plan.TraceID, "P7", "diagnosis cause=%s reason=%s", cause, reason)
}

// matchCandidateNodes는 마이그레이션 "목적지" 후보만 반환한다. 원본 노드(source_node)는 옮겨갈 곳이
// 아니므로 후보에서 제외한다 — 그래야 Match([P3])가 원본이 아니라 목적지(target_node)를 선택한다.
// (plan에는 source_node/target_node만 있으므로 source 제외 시 목적지만 남는다.)
func matchCandidateNodes(plan *types.ActionPlanV1) []matching.NodeCapability {
	var nodes []matching.NodeCapability
	seen := map[string]bool{}
	src := strings.TrimSpace(sourceNode(plan))
	for _, node := range []string{plan.Target.NodeName} {
		node = strings.TrimSpace(node)
		if node == "" || node == src || seen[node] {
			continue
		}
		seen[node] = true
		nodes = append(nodes, matching.NodeCapability{Node: node})
	}
	return nodes
}

// matchScoreEvidence는 추천 후보(정렬 후 첫 candidate)의 FinalScore를 로그용 문자열로 변환한다.
// FinalScore가 nil(component 미상)이면 "unavailable"을 반환해 값을 지어내지 않는다.
func matchScoreEvidence(result *types.MatchResultV1) string {
	if result == nil || len(result.Candidates) == 0 || result.Candidates[0].FinalScore == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.2f", *result.Candidates[0].FinalScore)
}

// diagnosisRules는 DiagnosisRules가 설정되지 않았을 때 기본 진단 임계값으로 대체한다.
func (s MigrationClosedLoop) diagnosisRules() metrics.DiagnosisThresholds {
	if s.DiagnosisRules.Version != "" {
		return s.DiagnosisRules
	}
	return metrics.DefaultDiagnosisThresholds()
}

func (s MigrationClosedLoop) capture(ctx context.Context, plan *types.ActionPlanV1, node string) (*types.StorageSnapshotV1, error) {
	pod := plan.Target.Name
	if node != "" && node == strings.TrimSpace(plan.Target.NodeName) {
		// 대상 노드 수집은 이동된 파드의 값이어야 한다 — 원본 파드 식별자로 수집하면 다른 워크로드 값이 섞인다.
		pod = stringParameter(plan.Parameters, migratedPodParam)
		if pod == "" {
			return nil, fmt.Errorf("이동된 파드 이름을 알 수 없어 대상 노드(%s) after 스냅샷 재수집 불가", node)
		}
	}
	snapshot, err := s.Collector.Collect(ctx, metrics.StorageIdentity{Pod: plan.Target.Namespace + "/" + pod, Node: node, PVC: stringParameter(plan.Parameters, "pvc"), TraceID: plan.TraceID, ContextID: plan.ContextID})
	if err != nil {
		return nil, err
	}
	if metricsUnavailable(snapshot) {
		return nil, fmt.Errorf("storage snapshot is missing, stale, or unavailable")
	}
	if err := s.Snapshots.Put(ctx, snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (s MigrationClosedLoop) updateContextSnapshot(ctx context.Context, plan *types.ActionPlanV1, reference string) error {
	current, err := s.ContextStore.Get(ctx, plan.ContextID)
	if err != nil {
		return err
	}
	if current.Revision != plan.ContextRevision || current.TraceID != plan.TraceID {
		return controller.ErrContextRevisionConflict
	}
	updated := *current
	updated.StorageSnapshotRef = reference
	saved, err := s.ContextStore.Put(ctx, &updated, current.Revision)
	if err != nil {
		return err
	}
	plan.ContextRevision = saved.Revision
	return nil
}

func (s MigrationClosedLoop) persist(ctx context.Context, plan *types.ActionPlanV1, result *types.ActionResultV1) (*types.ActionResultV1, error) {
	if store, ok := s.Results.(PersistentActionStore); ok {
		if err := store.PutPlan(ctx, plan); err != nil {
			return nil, err
		}
	}
	explainUnmeasuredEffect(result)
	result.APIVersion = types.ActionAPIVersionV1
	result.ActionID = plan.ActionID
	result.ActionType = plan.ActionType
	result.Target = plan.Target
	result.TraceID = plan.TraceID
	result.ContextID = plan.ContextID
	result.ContextRevision = plan.ContextRevision
	result.IdempotencyKey = plan.IdempotencyKey
	if result.Result == nil {
		result.Result = map[string]interface{}{}
	}
	recordTriggerEvidence(plan, result)
	if result.AfterSnapshotRef == "" {
		result.AfterSnapshotRef = plan.AfterSnapshotRef
	}
	if executedTerminal(result.Status) && result.CooldownKey == "" {
		result.CooldownKey = migrationCooldownKey(plan.Target.Namespace, plan.Target.Name, stringParameter(plan.Parameters, "cause"))
		result.CooldownUntil = s.now().Add(s.cooldown())
	}
	if executedTerminal(result.Status) && result.Effect.Classification == "" {
		result.Effect.Classification = "UNKNOWN"
	}
	if len(result.Outbox) == 0 && executedTerminal(result.Status) {
		payload := fmt.Sprintf(`{"action_id":%q,"trace_id":%q,"status":%q,"effect":%q}`, result.ActionID, result.TraceID, result.Status, result.Effect.Classification)
		notConfigured := map[string]interface{}{}
		for _, destination := range FeedbackDestinations {
			if s.FeedbackEndpoints != nil && !s.FeedbackEndpoints.Configured(destination) {
				notConfigured[destination] = "not_configured"
				continue
			}
			result.Outbox = append(result.Outbox, types.ActionOutboxEntry{EventID: result.ActionID + ":" + destination, Destination: destination, Payload: payload, CreatedAt: s.now(), Status: "pending", MaxAttempts: 5, NextAttemptAt: s.now()})
		}
		if len(notConfigured) > 0 {
			result.Result["feedback"] = notConfigured
		}
	}
	if err := s.Results.Put(ctx, result); err != nil {
		return nil, err
	}
	persisted := result
	if store, ok := s.Results.(PersistentActionStore); ok {
		stored, err := store.GetResultByActionID(ctx, result.ActionID)
		if err != nil {
			return nil, err
		}
		persisted = stored
	}
	if recorder, ok := s.Runner.(migrationActionResultRecorder); ok && persisted.OperatorID != "" {
		if err := recorder.RecordActionResult(ctx, persisted.OperatorID, persisted); err != nil {
			return nil, err
		}
	}
	// 역이동(롤백) plan 은 "rollback result" 로 남긴다 — 같은 trace 의 원 이동 결과 줄과 하네스가 헷갈리지 않게.
	kind := "migration result"
	if isRollbackPlan(plan) {
		kind = "rollback result rollback_of=" + stringParameter(plan.Parameters, paramRollbackOf)
	}
	logP(plan.TraceID, "P6", "%s status=%s effect=%s verification=%s verification_reason=%q %s", kind, persisted.Status, persisted.Effect.Classification, persisted.Verification, persisted.VerificationReason, effectEvidence(persisted.Effect))
	return cloneResult(persisted), nil
}

func terminalResult(plan *types.ActionPlanV1, running *types.ActionResultV1, status types.ActionResultStatus, failure, evidence string) *types.ActionResultV1 {
	result := &types.ActionResultV1{Status: status, OperatorID: running.OperatorID, BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: running.StartedAt, CompletedAt: time.Now().UTC(), Error: failure, RollbackRequired: status == types.ActionResultFailed || status == types.ActionResultTimedOut, Evidence: []string{evidence}}
	return result
}

func executedTerminal(status types.ActionResultStatus) bool {
	switch status {
	case types.ActionResultSucceeded, types.ActionResultFailed, types.ActionResultTimedOut, types.ActionResultRollbackNotSupported,
		types.ActionResultRollbackPending, types.ActionResultRolledBack, types.ActionResultRollbackFailed:
		return true
	default:
		return false
	}
}

func validateMigrationPlan(plan *types.ActionPlanV1) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	if plan.ActionType != types.ActionTypeMigration || !strings.EqualFold(plan.Target.Kind, "Pod") || strings.TrimSpace(plan.Target.NodeName) == "" || sourceNode(plan) == "" || stringParameter(plan.Parameters, "pvc") == "" {
		return fmt.Errorf("migration target node, source_node, and pvc are required")
	}
	return nil
}

func metricsUnavailable(snapshot *types.StorageSnapshotV1) bool {
	if snapshot == nil {
		return true
	}
	for _, sample := range []types.MetricSample{snapshot.Metrics.ReadIOPS, snapshot.Metrics.WriteIOPS} {
		if sample.Stale || sample.Availability != "available" || sample.Value == nil {
			return true
		}
	}
	return false
}

func snapshotReference(snapshot *types.StorageSnapshotV1) string {
	return fmt.Sprintf("%s@%d", snapshot.SnapshotID, snapshot.Revision)
}

func sourceNode(plan *types.ActionPlanV1) string {
	return stringParameter(plan.Parameters, "source_node")
}

func stringParameter(parameters map[string]interface{}, key string) string {
	if parameters == nil {
		return ""
	}
	value, _ := parameters[key].(string)
	return strings.TrimSpace(value)
}

func (s MigrationClosedLoop) enabled() bool {
	if s.Enabled != nil {
		return s.Enabled()
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_ACTION_ENABLED")), "true")
}

func (s MigrationClosedLoop) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// migratedPodParam은 plan.Parameters에 기록하는 이동된 파드 이름 키다.
const migratedPodParam = "migrated_pod"

func (s MigrationClosedLoop) cooldown() time.Duration {
	if s.Cooldown > 0 {
		return s.Cooldown
	}
	return 10 * time.Minute
}

func migrationCooldownKey(namespace, target, cause string) string {
	return strings.Join([]string{namespace, target, cause}, "\x00")
}

// effectEvidence는 [P6] 효과 판정 근거(전/후 처리량·변화율·출처·사유)다.
func effectEvidence(e types.ActionEffect) string {
	f := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprintf("%.0f", *p)
	}
	d := "-"
	if e.ThroughputDeltaRatio != nil {
		d = fmt.Sprintf("%+.3f", *e.ThroughputDeltaRatio)
	}
	g := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprintf("%.1f", *p)
	}
	pr := "-"
	if e.ProgressDeltaRatio != nil {
		pr = fmt.Sprintf("%+.3f", *e.ProgressDeltaRatio)
	}
	pb := e.ProgressBasis
	if pb == "" {
		pb = "-"
	}
	return fmt.Sprintf("basis=%s before_bps=%s after_bps=%s delta=%s source_pct_before=%s source_pct_after=%s relief_points=%s workload_cpu_m_before=%s workload_cpu_m_after=%s progress=%s source=%q reason=%q progress_basis=%s rate_before=%s rate_after=%s dpe_before=%s dpe_after=%s progress_unavailable=%q",
		e.Basis, f(e.BeforeThroughputBPS), f(e.AfterThroughputBPS), d, g(e.BeforeSourcePct), g(e.AfterSourcePct), g(e.SourceReliefPoints), g(e.BeforeWorkloadCPUMilli), g(e.AfterWorkloadCPUMilli), pr, e.Source, e.Reason,
		pb, g(e.BeforeRate), g(e.AfterRate), g(e.BeforeDPE), g(e.AfterDPE), e.ProgressUnavailableReason) + reportSuffix(e.Report)
}

// reportSuffix 는 v2.13 보고서 판정 근거를 [P6] 줄 끝에 붙인다(legacy 판정이면 report=legacy).
func reportSuffix(r *types.ReportJudgement) string {
	if r == nil {
		return " report=legacy"
	}
	return " " + r.Text()
}

// explainUnmeasuredEffect는 실패·타임아웃 결과(모든 실패 경로 공통)의 효과를 UNKNOWN + 사유 + unverified로 채운다.
// 실행되지 않았거나 끝나지 않은 마이그레이션은 효과 판정 대상이 아니다(측정 불가의 기능적 사유를 남김).
func explainUnmeasuredEffect(result *types.ActionResultV1) {
	if result == nil || (result.Status != types.ActionResultFailed && result.Status != types.ActionResultTimedOut) || result.Effect.Reason != "" {
		return
	}
	why := strings.TrimSpace(result.Error)
	if len(result.Evidence) > 0 {
		why = strings.TrimSpace(why + " (" + result.Evidence[0] + ")")
	}
	reason := fmt.Sprintf("마이그레이션 %s로 효과 판정 대상 아님: %s", result.Status, why)
	result.Effect = types.ActionEffect{Classification: "UNKNOWN", Reason: reason}
	result.Verification, result.VerificationReason = types.VerificationUnverified, reason
}
