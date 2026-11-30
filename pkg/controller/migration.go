package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/checkpointseq"
	"ai-storage-orchestrator/pkg/completionguard"
	"ai-storage-orchestrator/pkg/gluesys"
	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/mountkey"
	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	stageDecode = "decode"
	stageFilter = "filter"
	stageOutput = "output"
)

// MigrationController manages pod migrations with persistent volume optimization
type MigrationController struct {
	k8sClient      *k8s.Client
	gluesysClient  gluesys.Integration
	planStore      *StageExecutionPlanStore
	contextConfig  ContextPersistenceConfig
	migrations     map[string]*MigrationJob
	migrationsMux  sync.RWMutex
	startMux       sync.Mutex
	persistMux     sync.Mutex
	metrics        *types.MigrationMetrics
	checkpointSize string // Default PV size for checkpoints
	concurrencyCh  chan struct{}
	jobStore       MigrationJobStore
	resultSink     MigrationResultSink
	postMetricWait time.Duration
	// v2.13 item 8: soft reservation (2PC) and Kueue A. nil reservations keeps the pre-v2.13 flow.
	reservations          ReservationManager
	kueueWorkloads        KueueWorkloads
	kueuePollInterval     time.Duration
	kueueAdmissionTimeout time.Duration
	// v2.13 bundle 3 item 5: 이동 작업 CPU·대역폭 상한(Enabled=false 면 기존과 같음).
	workCaps k8s.WorkCaps
}

// MigrationResultSink는 Controller 종료 상태를 공통 ActionResult 경로에 전달한다.
type MigrationResultSink interface {
	ReconcileMigrationResult(ctx context.Context, actionID, migrationID string, status types.MigrationStatus, message, newPodName string) error
}

// MigrationJob represents an active migration job
type MigrationJob struct {
	ID      string
	Request *types.MigrationRequest
	// OwnerRef is the target pod's controlling owner reference, captured once at job
	// creation. Owner-aware cleanup (deleteOriginalPod) relies on this cached value so it
	// never depends on a second, fallible pod fetch: a transient GetPod failure must not
	// silently degrade a Job-owned migration into a plain pod delete (which the Job would
	// then recreate). nil for bare pods (no controller).
	OwnerRef  *metav1.OwnerReference
	TargetRef *MigrationTargetReference
	Status    types.MigrationStatus
	Details   *types.MigrationDetails
	Context   *types.ContextEnvelopeV1
	StartTime time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	recovered bool

	TraceID           string
	ActionID          string
	IdempotencyKey    string
	ActionStatus      types.ActionResultStatus
	BeforeSnapshotRef string
	AfterSnapshotRef  string
	CooldownKey       string
	CooldownUntil     time.Time
	Outbox            []types.ActionOutboxEntry
}

// NewMigrationController creates a new migration controller.
// gluesysClient can be nil; in that case Gluesys integration is disabled.
func NewMigrationController(k8sClient *k8s.Client, gluesysClient gluesys.Integration, planStore *StageExecutionPlanStore, contextConfig ...ContextPersistenceConfig) *MigrationController {
	maxConcurrent := 3
	if raw := strings.TrimSpace(os.Getenv("MAX_CONCURRENT_MIGRATIONS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			maxConcurrent = n
		}
	}
	persistence := ContextPersistenceConfig{}
	if len(contextConfig) > 0 {
		persistence = contextConfig[0]
	}
	return &MigrationController{
		k8sClient:      k8sClient,
		gluesysClient:  gluesysClient,
		planStore:      planStore,
		contextConfig:  persistence,
		migrations:     make(map[string]*MigrationJob),
		metrics:        &types.MigrationMetrics{},
		checkpointSize: "1Gi", // Default 1GB for checkpoint storage
		concurrencyCh:  make(chan struct{}, maxConcurrent),
		postMetricWait: 30 * time.Second,
	}
}

// SetMigrationJobStore는 MigrationController의 실행 상태 영속 저장소를 주입한다.
func (mc *MigrationController) SetMigrationJobStore(store MigrationJobStore) {
	if mc != nil {
		mc.jobStore = store
	}
}

// SetMigrationResultSink는 Controller 결과를 ActionResult와 outbox에 반영할 sink를 주입한다.
func (mc *MigrationController) SetMigrationResultSink(sink MigrationResultSink) {
	if mc != nil {
		mc.resultSink = sink
	}
}

// RecoverMigrations는 영속 job을 메모리에 복원하고 실행 중 job의 안전한 재개를 예약한다.
func (mc *MigrationController) RecoverMigrations(ctx context.Context) error {
	return mc.restoreMigrations(ctx, true)
}

// RestoreMigrationState는 실제 실행을 재개하지 않고 영속 job을 조회 가능 상태로 복원한다.
func (mc *MigrationController) RestoreMigrationState(ctx context.Context) error {
	return mc.restoreMigrations(ctx, false)
}

func (mc *MigrationController) restoreMigrations(ctx context.Context, resume bool) error {
	if mc == nil || mc.jobStore == nil {
		return fmt.Errorf("migration job store is not configured")
	}
	records, err := mc.jobStore.List(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		job, recoverErr := mc.restoreMigrationJob(record)
		if recoverErr != nil {
			return recoverErr
		}
		mc.migrationsMux.Lock()
		mc.migrations[job.ID] = job
		mc.migrationsMux.Unlock()
		if !resume {
			continue
		}
		if job.Status != types.MigrationStatusPending && job.Status != types.MigrationStatusRunning {
			mc.migrationsMux.RLock()
			message := mc.getStatusMessage(job.Status)
			if job.Details != nil && job.Details.ErrorMessage != "" {
				message = job.Details.ErrorMessage
			}
			mc.migrationsMux.RUnlock()
			mc.reconcileActionResult(job, message)
			continue
		}
		remaining := migrationTimeout(job.Request) - time.Since(job.StartTime)
		if remaining <= 0 {
			mc.failMigration(job, "migration recovery deadline exceeded")
			continue
		}
		job.ctx, job.cancel = context.WithTimeout(context.Background(), remaining)
		go mc.resumeRecoveredMigration(job)
	}
	return nil
}

func (mc *MigrationController) restoreMigrationJob(record *MigrationJobRecord) (*MigrationJob, error) {
	if record == nil || record.ID == "" || record.Request == nil || record.Request.PodNamespace == "" {
		return nil, fmt.Errorf("invalid persisted migration job")
	}
	details := cloneMigrationDetails(record.Details)
	if details == nil {
		details = &types.MigrationDetails{StartTime: record.StartTime}
	}
	return &MigrationJob{
		ID:                record.ID,
		Request:           cloneMigrationRequest(record.Request),
		OwnerRef:          cloneOwnerReference(record.OwnerRef),
		TargetRef:         cloneMigrationTargetReference(record.TargetRef),
		Status:            record.Status,
		Details:           details,
		Context:           cloneContextEnvelope(record.Context),
		TraceID:           record.TraceID,
		ActionID:          record.ActionID,
		IdempotencyKey:    record.IdempotencyKey,
		ActionStatus:      record.ActionStatus,
		BeforeSnapshotRef: record.BeforeSnapshotRef,
		AfterSnapshotRef:  record.AfterSnapshotRef,
		CooldownKey:       record.CooldownKey,
		CooldownUntil:     record.CooldownUntil,
		Outbox:            cloneActionOutbox(record.Outbox),
		StartTime:         record.StartTime,
		recovered:         true,
	}, nil
}

func (mc *MigrationController) resumeRecoveredMigration(job *MigrationJob) {
	select {
	case mc.concurrencyCh <- struct{}{}:
		mc.executeMigration(job)
	case <-job.ctx.Done():
		mc.failMigration(job, "migration recovery deadline exceeded")
	}
}

func migrationTimeout(request *types.MigrationRequest) time.Duration {
	if request == nil || request.Timeout <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(request.Timeout) * time.Second
}

func (mc *MigrationController) persistMigrationJob(job *MigrationJob) error {
	if mc == nil || mc.jobStore == nil || job == nil {
		return nil
	}
	mc.migrationsMux.RLock()
	record := &MigrationJobRecord{
		ID:                job.ID,
		Request:           cloneMigrationRequest(job.Request),
		OwnerRef:          cloneOwnerReference(job.OwnerRef),
		TargetRef:         cloneMigrationTargetReference(job.TargetRef),
		Status:            job.Status,
		Details:           cloneMigrationDetails(job.Details),
		Context:           cloneContextEnvelope(job.Context),
		TraceID:           job.TraceID,
		ActionID:          job.ActionID,
		IdempotencyKey:    job.IdempotencyKey,
		ActionStatus:      job.ActionStatus,
		BeforeSnapshotRef: job.BeforeSnapshotRef,
		AfterSnapshotRef:  job.AfterSnapshotRef,
		CooldownKey:       job.CooldownKey,
		CooldownUntil:     job.CooldownUntil,
		Outbox:            cloneActionOutbox(job.Outbox),
		StartTime:         job.StartTime,
		UpdatedAt:         time.Now().UTC(),
	}
	mc.migrationsMux.RUnlock()
	mc.persistMux.Lock()
	defer mc.persistMux.Unlock()
	if err := mc.jobStore.Put(context.Background(), record); err != nil {
		return err
	}
	canonical, err := mc.jobStore.Get(context.Background(), job.ID)
	if err != nil || canonical == nil || !migrationStatusIsTerminal(canonical.Status) {
		return err
	}
	// 다른 Controller가 먼저 종료했다면 로컬 복구 루프도 같은 불변 상태를 관측해야 한다.
	mc.migrationsMux.Lock()
	job.Status = canonical.Status
	job.Details = cloneMigrationDetails(canonical.Details)
	job.ActionStatus = canonical.ActionStatus
	job.BeforeSnapshotRef = canonical.BeforeSnapshotRef
	job.AfterSnapshotRef = canonical.AfterSnapshotRef
	job.CooldownKey = canonical.CooldownKey
	job.CooldownUntil = canonical.CooldownUntil
	job.Outbox = cloneActionOutbox(canonical.Outbox)
	mc.migrationsMux.Unlock()
	return nil
}

func cloneMigrationRequest(request *types.MigrationRequest) *types.MigrationRequest {
	if request == nil {
		return nil
	}
	copied := *request
	copied.ResourceRequests = cloneStringMap(request.ResourceRequests)
	copied.NodeSelector = cloneStringMap(request.NodeSelector)
	copied.StorageAnnotations = cloneStringMap(request.StorageAnnotations)
	copied.PolicyAnnotations = cloneStringMap(request.PolicyAnnotations)
	copied.Context = cloneContextEnvelope(request.Context)
	return &copied
}

func cloneOwnerReference(reference *metav1.OwnerReference) *metav1.OwnerReference {
	if reference == nil {
		return nil
	}
	copied := *reference
	return &copied
}

func cloneMigrationTargetReference(reference *MigrationTargetReference) *MigrationTargetReference {
	if reference == nil {
		return nil
	}
	copied := *reference
	return &copied
}

func cloneActionOutbox(entries []types.ActionOutboxEntry) []types.ActionOutboxEntry {
	return append([]types.ActionOutboxEntry(nil), entries...)
}

func cloneContextEnvelope(envelope *types.ContextEnvelopeV1) *types.ContextEnvelopeV1 {
	if envelope == nil {
		return nil
	}
	copied := *envelope
	return &copied
}

// StartMigration은 기존 직접 API의 Migration 요청을 시작한다.
func (mc *MigrationController) StartMigration(req *types.MigrationRequest) (*types.MigrationResponse, error) {
	return mc.startMigration(req, nil)
}

// StartMigrationForAction은 기존 ActionPlan 식별자를 보존하며 Migration 요청을 시작한다.
func (mc *MigrationController) StartMigrationForAction(req *types.MigrationRequest, plan *types.ActionPlanV1) (*types.MigrationResponse, error) {
	return mc.startMigration(req, plan)
}

func (mc *MigrationController) startMigration(req *types.MigrationRequest, plan *types.ActionPlanV1) (*types.MigrationResponse, error) {
	if mc == nil {
		return nil, fmt.Errorf("migration controller is nil")
	}
	mc.startMux.Lock()
	defer mc.startMux.Unlock()
	if existing, err := mc.findExistingMigration(req, plan); err != nil {
		return nil, err
	} else if existing != nil {
		return mc.migrationResponse(existing, "Migration already exists (reused)"), nil
	}
	if err := mc.resolveMigrationTarget(req); err != nil {
		return nil, err
	}

	// Fail-closed: non-Job controller-managed pods are unsupported by the single-pod migration
	// model. Reject before any side effect (no goroutine, no optimized pod, no external storage
	// hook). Job-owned pods pass through; ownerRef is the captured Job owner (nil otherwise),
	// cached on the job so owner-aware cleanup needs no second fetch.
	if ok, why := completionguard.AllowMigration(os.Getenv, completionguard.Form(req.StorageAnnotations, req.PolicyAnnotations), req.Stage); !ok {
		return nil, fmt.Errorf("%s", why)
	}

	resp, rejected, ownerRef := mc.rejectIfControllerManaged(req)
	if rejected {
		if job := mc.migrationByID(resp.MigrationID); job != nil {
			targetReference, _ := mc.captureMigrationTargetReference(req)
			mc.migrationsMux.Lock()
			job.TargetRef = targetReference
			mc.migrationsMux.Unlock()
			mc.applyActionPlan(job, plan)
			if err := mc.persistMigrationJob(job); err != nil {
				return nil, err
			}
			mc.reconcileActionResult(job, resp.Message)
		}
		return resp, nil
	}
	targetRef, err := mc.captureMigrationTargetReference(req)
	if err != nil {
		return nil, err
	}

	// #14 멱등성: 같은 Pod에 이미 진행 중(Pending/Running)인 마이그가 있으면 새로 시작하지 않고
	// 기존 것을 반환한다. forecaster가 cpu+memory 등으로 같은 Pod에 migration 정책을 여러 개 내도
	// 동시 중복 마이그(중복 optimized pod·OutOfcpu·original-not-found)를 막는다. (#9-B autoscaler dedup과 동일 패턴)
	if existing, duplicateErr := mc.findExistingMigration(req, plan); duplicateErr != nil {
		return nil, duplicateErr
	} else if existing != nil {
		log.Printf("Migration %s reused for %s/%s (idempotent — already in progress)", existing.ID, req.PodNamespace, req.PodName)
		return mc.migrationResponse(existing, "Migration already in progress for pod (reused)"), nil
	}

	contextEnvelope, err := mc.saveExecutionContext(req)
	if err != nil {
		return nil, err
	}
	mc.saveStageExecutionPlanForMigration(req, contextEnvelope)

	if checkpointseq.ModeActive(os.Getenv(checkpointseq.EnvMode)) {
		writeLimit := 0
		if raw := strings.TrimSpace(os.Getenv("CHECKPOINT_WRITE_MOVE_LIMIT")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				writeLimit = n
			}
		}
		window := strings.EqualFold(strings.TrimSpace(req.Stage), "checkpoint-write")
		mc.migrationsMux.RLock()
		inFlight := 0
		for _, existing := range mc.migrations {
			if existing == nil || (existing.Status != types.MigrationStatusPending && existing.Status != types.MigrationStatusRunning) {
				continue
			}
			inFlight++
			if existing.Request != nil && strings.EqualFold(strings.TrimSpace(existing.Request.Stage), "checkpoint-write") {
				window = true
			}
		}
		mc.migrationsMux.RUnlock()
		ok, status := checkpointseq.Admit(os.Getenv(checkpointseq.EnvMode), window, inFlight, cap(mc.concurrencyCh), writeLimit)
		if status != "" {
			log.Printf("migration checkpoint window: %s", status)
		}
		if !ok {
			return nil, fmt.Errorf("checkpoint write move cap: %s", status)
		}
	}

	select {
	case mc.concurrencyCh <- struct{}{}:
	default:
		return nil, fmt.Errorf("too many concurrent migrations in progress")
	}

	// Generate unique migration ID
	migrationID := fmt.Sprintf("migration-%s", uuid.New().String()[:8])

	// Create migration job
	ctx, cancel := context.WithTimeout(context.Background(), migrationTimeout(req))

	job := &MigrationJob{
		ID:        migrationID,
		Request:   req,
		OwnerRef:  ownerRef,
		TargetRef: targetRef,
		Status:    types.MigrationStatusPending,
		StartTime: time.Now(),
		Details: &types.MigrationDetails{
			StartTime: time.Now(),
		},
		Context: contextEnvelope,
		ctx:     ctx,
		cancel:  cancel,
	}
	mc.applyActionPlan(job, plan)

	// Store migration job
	mc.migrationsMux.Lock()
	mc.migrations[migrationID] = job
	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		mc.migrationsMux.Lock()
		delete(mc.migrations, migrationID)
		mc.migrationsMux.Unlock()
		<-mc.concurrencyCh
		cancel()
		return nil, fmt.Errorf("persist migration job: %w", err)
	}

	// Start migration in background
	go mc.executeMigration(job)

	return &types.MigrationResponse{
		MigrationID:     migrationID,
		Status:          types.MigrationStatusPending,
		Message:         "Migration started",
		Details:         job.Details,
		ContextID:       contextID(contextEnvelope),
		ContextRevision: contextRevision(contextEnvelope),
	}, nil
}

func (mc *MigrationController) findExistingMigration(req *types.MigrationRequest, plan *types.ActionPlanV1) (*MigrationJob, error) {
	mc.migrationsMux.RLock()
	for _, job := range mc.migrations {
		if migrationRequestMatches(job, req, plan) {
			mc.migrationsMux.RUnlock()
			return job, nil
		}
	}
	mc.migrationsMux.RUnlock()
	if mc.jobStore == nil {
		return nil, nil
	}
	records, err := mc.jobStore.List(context.Background())
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		job, restoreErr := mc.restoreMigrationJob(record)
		if restoreErr != nil {
			return nil, restoreErr
		}
		if !migrationRequestMatches(job, req, plan) {
			continue
		}
		mc.migrationsMux.Lock()
		mc.migrations[job.ID] = job
		mc.migrationsMux.Unlock()
		return job, nil
	}
	return nil, nil
}

func migrationRequestMatches(job *MigrationJob, req *types.MigrationRequest, plan *types.ActionPlanV1) bool {
	if job == nil {
		return false
	}
	if plan != nil && ((plan.ActionID != "" && job.ActionID == plan.ActionID) || (plan.IdempotencyKey != "" && job.IdempotencyKey == plan.IdempotencyKey)) {
		return true
	}
	return req != nil && req.PodName != "" && job.Request != nil &&
		(job.Status == types.MigrationStatusPending || job.Status == types.MigrationStatusRunning) &&
		job.Request.PodName == req.PodName && job.Request.PodNamespace == req.PodNamespace
}

func (mc *MigrationController) migrationResponse(job *MigrationJob, message string) *types.MigrationResponse {
	if job == nil {
		return nil
	}
	mc.migrationsMux.RLock()
	defer mc.migrationsMux.RUnlock()
	return &types.MigrationResponse{MigrationID: job.ID, Status: job.Status, Message: message, Details: cloneMigrationDetails(job.Details), ContextID: contextID(job.Context), ContextRevision: contextRevision(job.Context)}
}

func (mc *MigrationController) migrationByID(migrationID string) *MigrationJob {
	mc.migrationsMux.RLock()
	defer mc.migrationsMux.RUnlock()
	return mc.migrations[migrationID]
}

func (mc *MigrationController) applyActionPlan(job *MigrationJob, plan *types.ActionPlanV1) {
	if job == nil || plan == nil {
		return
	}
	mc.migrationsMux.Lock()
	defer mc.migrationsMux.Unlock()
	job.TraceID = plan.TraceID
	job.ActionID = plan.ActionID
	job.IdempotencyKey = plan.IdempotencyKey
	job.BeforeSnapshotRef = plan.BeforeSnapshotRef
}

func (mc *MigrationController) captureMigrationTargetReference(req *types.MigrationRequest) (*MigrationTargetReference, error) {
	if mc == nil || mc.k8sClient == nil || req == nil {
		return nil, fmt.Errorf("migration target reference is not configured")
	}
	pod, err := mc.k8sClient.GetPod(context.Background(), req.PodNamespace, req.PodName)
	if err != nil {
		return nil, err
	}
	owner := k8s.ControllerOwnerRef(pod)
	if k8s.IsMigratableController(owner) {
		return &MigrationTargetReference{Kind: owner.Kind, Namespace: pod.Namespace, Name: owner.Name, UID: owner.UID}, nil
	}
	return &MigrationTargetReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}, nil
}

// RecordActionResult는 ActionResult의 Snapshot, cooldown, outbox 상태를 Migration 레코드에 반영한다.
func (mc *MigrationController) RecordActionResult(_ context.Context, migrationID string, result *types.ActionResultV1) error {
	if mc == nil || result == nil {
		return fmt.Errorf("migration controller and action result are required")
	}
	job := mc.migrationByID(migrationID)
	if job == nil {
		return fmt.Errorf("migration not found: %s", migrationID)
	}
	mc.migrationsMux.Lock()
	job.TraceID = result.TraceID
	job.ActionID = result.ActionID
	job.IdempotencyKey = result.IdempotencyKey
	job.ActionStatus = result.Status
	job.BeforeSnapshotRef = result.BeforeSnapshotRef
	job.AfterSnapshotRef = result.AfterSnapshotRef
	job.CooldownKey = result.CooldownKey
	job.CooldownUntil = result.CooldownUntil
	job.Outbox = cloneActionOutbox(result.Outbox)
	mc.migrationsMux.Unlock()
	return mc.persistMigrationJob(job)
}

func (mc *MigrationController) reconcileActionResult(job *MigrationJob, message string) {
	if mc == nil || mc.resultSink == nil || job == nil {
		return
	}
	mc.migrationsMux.RLock()
	actionID := job.ActionID
	migrationID := job.ID
	status := job.Status
	newPod := ""
	if job.Details != nil {
		newPod = job.Details.NewPodName
	}
	mc.migrationsMux.RUnlock()
	if actionID == "" {
		return
	}
	if err := mc.resultSink.ReconcileMigrationResult(context.Background(), actionID, migrationID, status, message, newPod); err != nil {
		log.Printf("Migration %s ActionResult reconciliation failed: %v", migrationID, err)
	}
}

// rejectIfControllerManaged fails closed on non-Job controller-managed pods. Job-owned pods are
// now handled by owner-aware migration (recreate-and-resume; the owning Job is deleted on
// cleanup) and pass through. If the target pod is owned by a ReplicaSet/Deployment, StatefulSet,
// or custom Workflow controller, it records a Rejected migration and returns (response, true, nil)
// WITHOUT any side effect — no goroutine, no optimized pod, no external storage hook. Migrating
// one such owned pod and deleting the original would just let the owning controller recreate it
// (duplicate pods, no request reduction), so we refuse rather than report a misleading success.
//
// The third return value is the pod's controlling owner reference when the pod passes through
// (rejected=false): the migratable Job owner for a Job-owned pod, or nil for a bare pod. Callers
// cache it on the migration job so owner-aware cleanup needs no second, fallible fetch.
func (mc *MigrationController) rejectIfControllerManaged(req *types.MigrationRequest) (*types.MigrationResponse, bool, *metav1.OwnerReference) {
	if req == nil || req.PodName == "" || req.PodNamespace == "" {
		return nil, false, nil
	}
	pod, err := mc.k8sClient.GetPod(context.Background(), req.PodNamespace, req.PodName)
	if err != nil {
		// Let the normal execution path surface fetch errors; don't mask them as a rejection.
		return nil, false, nil
	}
	owner := k8s.ControllerOwnerRef(pod)
	if owner == nil {
		return nil, false, nil
	}
	if k8s.IsMigratableController(owner) {
		// Job 소유 파드는 owner-aware 마이그레이션으로 처리한다(거부하지 않음).
		// owner ref를 caller가 job에 캐시해, cleanup 시 재fetch 없이 소유 Job을 삭제한다.
		return nil, false, owner
	}

	id := fmt.Sprintf("migration-%s", uuid.New().String()[:8])
	msg := fmt.Sprintf("controller-managed pod migration is unsupported (ControllerManagedPodUnsupported): "+
		"pod=%s/%s is owned by %s/%s. Migrate the workload through its owning controller instead.",
		req.PodNamespace, req.PodName, owner.Kind, owner.Name)

	now := time.Now()
	details := &types.MigrationDetails{StartTime: now, EndTime: &now}
	job := &MigrationJob{
		ID:        id,
		Request:   req,
		Status:    types.MigrationStatusRejected,
		StartTime: now,
		Details:   details,
	}
	mc.migrationsMux.Lock()
	mc.migrations[id] = job
	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		log.Printf("Migration %s rejection persistence failed: %v", id, err)
	}

	log.Printf("Migration %s rejected (ControllerManagedPodUnsupported): pod=%s/%s owner=%s/%s",
		id, req.PodNamespace, req.PodName, owner.Kind, owner.Name)

	return &types.MigrationResponse{
		MigrationID: id,
		Status:      types.MigrationStatusRejected,
		Message:     msg,
		Details:     details,
	}, true, nil
}

func (mc *MigrationController) resolveMigrationTarget(req *types.MigrationRequest) error {
	if req == nil {
		return fmt.Errorf("migration request is nil")
	}

	req.PodName = strings.TrimSpace(req.PodName)
	req.PodNamespace = strings.TrimSpace(req.PodNamespace)
	req.WorkloadName = strings.TrimSpace(req.WorkloadName)
	req.WorkloadNamespace = strings.TrimSpace(req.WorkloadNamespace)
	req.WorkloadType = strings.TrimSpace(req.WorkloadType)
	req.SourceNode = strings.TrimSpace(req.SourceNode)
	req.TargetNode = strings.TrimSpace(req.TargetNode)

	hasPodPair := req.PodName != "" && req.PodNamespace != ""
	hasWorkloadPair := req.WorkloadName != "" && req.WorkloadNamespace != ""
	useResolver := hasWorkloadPair || strings.EqualFold(req.WorkloadType, k8s.WorkloadTypeAuto)

	if req.WorkloadType == "" {
		req.WorkloadType = k8s.WorkloadTypeAuto
	}

	if !useResolver && hasPodPair {
		pod, err := mc.k8sClient.GetPod(context.Background(), req.PodNamespace, req.PodName)
		if err != nil {
			return err
		}
		if req.SourceNode == "" {
			req.SourceNode = strings.TrimSpace(pod.Spec.NodeName)
		}
		return nil
	}

	if !hasWorkloadPair {
		if hasPodPair {
			pod, err := mc.k8sClient.GetPod(context.Background(), req.PodNamespace, req.PodName)
			if err != nil {
				return err
			}
			if req.SourceNode == "" {
				req.SourceNode = strings.TrimSpace(pod.Spec.NodeName)
			}
			return nil
		}
		return fmt.Errorf("workload_name/workload_namespace are required when workload-based resolution is used")
	}

	target, err := mc.k8sClient.ResolveWorkloadTarget(
		context.Background(),
		req.WorkloadNamespace,
		req.WorkloadName,
		req.WorkloadType,
		k8s.PolicyTypeMigration,
		req.Stage,
		true,
	)
	if err != nil {
		if waitingErr, ok := err.(*k8s.WaitingForTargetError); ok {
			log.Printf(
				"Migration target waiting: requested_workload_name=%s requested_workload_type=%s resolved_kind=%s selector=%s selected_pod=%s source_node=%s target_node=%s waiting_reason=%s",
				req.WorkloadName,
				req.WorkloadType,
				waitingErr.WorkloadType,
				"",
				"",
				"",
				req.TargetNode,
				waitingErr.Reason,
			)
		}
		return err
	}
	if len(target.RunningPods) == 0 {
		waitingErr := k8s.NewWaitingForTargetError(
			req.WorkloadNamespace,
			req.WorkloadName,
			target.Kind,
			k8s.PolicyTypeMigration,
			"resolved workload has no running pods",
		)
		log.Printf(
			"Migration target waiting: requested_workload_name=%s requested_workload_type=%s resolved_kind=%s selector=%s selected_pod=%s source_node=%s target_node=%s waiting_reason=%s",
			req.WorkloadName,
			req.WorkloadType,
			target.Kind,
			target.Selector,
			"",
			"",
			req.TargetNode,
			waitingErr.Reason,
		)
		return waitingErr
	}

	selectedPod := target.RunningPods[0]
	req.PodName = selectedPod.Name
	req.PodNamespace = selectedPod.Namespace
	req.SourceNode = strings.TrimSpace(selectedPod.Spec.NodeName)

	log.Printf(
		"Migration target resolved: requested_workload_name=%s requested_workload_type=%s resolved_kind=%s selector=%s selected_pod=%s source_node=%s target_node=%s waiting_reason=%s",
		req.WorkloadName,
		req.WorkloadType,
		target.Kind,
		target.Selector,
		selectedPod.Name,
		req.SourceNode,
		req.TargetNode,
		"",
	)
	return nil
}

func (mc *MigrationController) saveStageExecutionPlanForMigration(req *types.MigrationRequest, contextEnvelope *types.ContextEnvelopeV1) {
	if mc == nil || mc.planStore == nil || req == nil {
		return
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.PolicyName)
	}
	if runID == "" {
		runID = strings.TrimSpace(req.PodName)
	}
	targetStage := strings.TrimSpace(req.Stage)
	if targetStage == "" {
		targetStage = stageOutput
	}
	namespace := strings.TrimSpace(req.PodNamespace)
	if namespace == "" {
		namespace = strings.TrimSpace(req.WorkloadNamespace)
	}
	policyAnnotations := map[string]string{
		"ai-storage/policy-name":   req.PolicyName,
		"ai-storage/policy-action": req.Action,
	}
	nodeSelector := map[string]string{
		"kubernetes.io/hostname": req.TargetNode,
	}
	mc.planStore.Save(&types.StageExecutionPlan{
		Namespace:        namespace,
		RunID:            runID,
		TargetStage:      targetStage,
		Kind:             "migration",
		SchedulerName:    firstNonEmpty(strings.TrimSpace(req.SchedulerName), "ai-storage-scheduler"),
		NodeSelector:     firstNonEmptyStringMap(req.NodeSelector, nodeSelector),
		Affinity:         req.Affinity,
		ResourceRequests: cloneStringMap(req.ResourceRequests),
		QueueLabel:       targetStage,
		StorageAnnotations: firstNonEmptyStringMap(req.StorageAnnotations, map[string]string{
			"ai-storage/stage":       targetStage,
			"ai-storage/target-node": req.TargetNode,
		}),
		PolicyAnnotations: firstNonEmptyStringMap(req.PolicyAnnotations, policyAnnotations),
		ContextID:         contextID(contextEnvelope),
		ContextRevision:   contextRevision(contextEnvelope),
	})
}

func (mc *MigrationController) saveExecutionContext(req *types.MigrationRequest) (*types.ContextEnvelopeV1, error) {
	if mc == nil || req == nil || !mc.contextConfig.Enabled {
		return nil, nil
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.PolicyName)
	}
	if runID == "" {
		runID = strings.TrimSpace(req.PodName)
	}
	stageID := strings.TrimSpace(req.Stage)
	if stageID == "" {
		stageID = stageOutput
	}
	namespace := strings.TrimSpace(req.PodNamespace)
	if namespace == "" {
		namespace = strings.TrimSpace(req.WorkloadNamespace)
	}
	return persistExecutionContext(context.Background(), mc.contextConfig, req.Context, namespace, runID, stageID)
}

func firstNonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func firstNonEmptyStringMap(primary, fallback map[string]string) map[string]string {
	if len(primary) > 0 {
		return cloneStringMap(primary)
	}
	return cloneStringMap(fallback)
}

// cloneMigrationDetails returns a deep copy of d so that callers outside the
// lock cannot race against background goroutines that mutate the live Details
// (e.g. recordStageTransition appends to StageHistory under migrationsMux.Lock).
func cloneMigrationDetails(d *types.MigrationDetails) *types.MigrationDetails {
	if d == nil {
		return nil
	}
	// Shallow copy of the struct first (copies all scalar / pointer fields by value).
	c := *d

	// Deep-copy every reference field that the writer goroutines mutate:

	// StageHistory: recorded by recordStageTransition (append → may reallocate).
	if d.StageHistory != nil {
		c.StageHistory = make([]types.StageTransition, len(d.StageHistory))
		copy(c.StageHistory, d.StageHistory)
	}

	// ContainerStates: written during captureContainerStates.
	if d.ContainerStates != nil {
		c.ContainerStates = make([]types.ContainerState, len(d.ContainerStates))
		copy(c.ContainerStates, d.ContainerStates)
	}

	// Pointer fields: copy the pointed-to values so the caller owns them.
	if d.EndTime != nil {
		t := *d.EndTime
		c.EndTime = &t
	}
	if d.Duration != nil {
		dur := *d.Duration
		c.Duration = &dur
	}
	if d.OriginalResources != nil {
		r := *d.OriginalResources
		c.OriginalResources = &r
	}
	if d.OptimizedResources != nil {
		r := *d.OptimizedResources
		c.OptimizedResources = &r
	}
	c.WorkCaps = d.WorkCaps.Clone()

	return &c
}

// GetMigrationStatus returns the current status of a migration
func (mc *MigrationController) GetMigrationStatus(migrationID string) (*types.MigrationResponse, error) {
	mc.migrationsMux.RLock()
	job, exists := mc.migrations[migrationID]
	var details *types.MigrationDetails
	var status types.MigrationStatus
	var id string
	var contextEnvelope *types.ContextEnvelopeV1
	if exists {
		// Deep-copy Details under the lock so the returned struct is fully owned
		// by the caller — no shared backing arrays with the live job.
		details = cloneMigrationDetails(job.Details)
		status = job.Status
		id = job.ID
		contextEnvelope = job.Context
	}
	mc.migrationsMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("migration %s not found", migrationID)
	}

	// buildStatusMessage reads job.Details.ErrorMessage; we already hold a copy
	// above, but buildStatusMessage also checks job.Status which we copied.
	// Rather than re-reading job under no lock, derive the message from copies.
	var message string
	if details != nil && details.ErrorMessage != "" {
		message = details.ErrorMessage
	} else {
		message = mc.getStatusMessage(status)
	}

	return &types.MigrationResponse{
		MigrationID:     id,
		Status:          status,
		Message:         message,
		Details:         details,
		ContextID:       contextID(contextEnvelope),
		ContextRevision: contextRevision(contextEnvelope),
	}, nil
}

// executeMigration performs the actual migration following the 3-step process from the paper
func (mc *MigrationController) executeMigration(job *MigrationJob) {
	defer func() {
		<-mc.concurrencyCh
		if job.cancel != nil {
			job.cancel()
		}
	}()

	log.Printf("Starting migration %s: %s/%s from %s to %s",
		job.ID, job.Request.PodNamespace, job.Request.PodName,
		job.Request.SourceNode, job.Request.TargetNode)

	// Best-effort hint to Gluesys before we touch Kubernetes resources.
	datasetName := ""
	if job.Details != nil {
		datasetName = job.Details.PVClaimName
	}
	if !job.recovered {
		log.Printf("[KETI->storage-backend] Requesting PrepareDataset hint (outcome logged by the storage backend adapter) for migration job %s dataset=%s", job.ID, datasetName)
		mc.notifyMantaPrepareDataset(job)
	}

	// Update status to running
	mc.updateJobStatus(job, types.MigrationStatusRunning)
	mc.migrationsMux.RLock()
	alreadyTerminal := migrationStatusIsTerminal(job.Status)
	mc.migrationsMux.RUnlock()
	if alreadyTerminal {
		return
	}

	mc.recordMigrationWorkCaps(job)

	// 재시작 전에 완료한 read-only capture는 영속 상태를 재사용해 삭제된 원본 Pod 재조회를 피한다.
	if len(job.Details.ContainerStates) == 0 {
		if err := mc.captureContainerStates(job); err != nil {
			mc.failMigration(job, fmt.Sprintf("Failed to capture container states: %v", err))
			return
		}
	}

	// v2.13 2PC PREPARE (+ Kueue A admitted-budget check) before anything exists on the destination.
	if err := mc.prepareMigration(job); err != nil {
		mc.failMigration(job, err.Error())
		return
	}

	// Step 2: Create checkpoint in Persistent Volume (if enabled)
	var checkpointPVC string
	if job.Request.PreservePV {
		checkpointPVC = job.Details.PVClaimName
		if checkpointPVC == "" {
			var err error
			checkpointPVC, err = mc.createCheckpoint(job)
			if err != nil {
				mc.failMigration(job, fmt.Sprintf("Failed to create checkpoint: %v", err))
				return
			}
			mc.migrationsMux.Lock()
			job.Details.CheckpointPath = checkpointPVC
			job.Details.PVClaimName = checkpointPVC
			mc.migrationsMux.Unlock()
			if err := mc.persistMigrationJob(job); err != nil {
				mc.failMigration(job, fmt.Sprintf("Failed to persist checkpoint state: %v", err))
				return
			}
		}
	}

	// Step 3: Stage pipeline execution (decode -> filter -> output)
	if err := mc.executeStagePipeline(job, checkpointPVC); err != nil {
		mc.failMigration(job, fmt.Sprintf("Failed to execute stage pipeline: %v", err))
		return
	}

	// Step 4: Delete original pod (Kueue A: only now — the moved Job is admitted and Running, reservation committed)
	releaseReason := "move complete: moved workload running on the reserved node, original deleted"
	if err := mc.deleteOriginalPod(job); err != nil {
		log.Printf("Warning: Failed to delete original pod: %v", err)
		releaseReason = "move complete: moved workload running on the reserved node; original delete failed: " + err.Error()
	}
	// 2PC RELEASE: the moved pod's requests are now counted on the node itself.
	mc.releaseMigrationReservation(job, releaseReason)

	// Step 5: Collect post-migration metrics
	if err := mc.collectPostMigrationMetrics(job); err != nil {
		log.Printf("Warning: Failed to collect post-migration metrics: %v", err)
	}

	// Step 6: Cleanup intermediate outputs (output stage is never removed)
	if err := mc.cleanupIntermediateArtifacts(job); err != nil {
		log.Printf("Warning: Failed to cleanup intermediate artifacts: %v", err)
	}

	// Complete migration
	mc.completeMigration(job)

	log.Printf("Migration %s completed successfully", job.ID)
}

// cleanupIntermediateArtifacts는 마이그레이션 완료 후 중간 산출물을 정리한다.
func (mc *MigrationController) cleanupIntermediateArtifacts(job *MigrationJob) error {
	if job == nil || job.Request == nil {
		return nil
	}

	// 체크포인트 PVC 정리
	if job.Details != nil && job.Details.PVClaimName != "" {
		if err := mc.k8sClient.DeletePVC(job.ctx, job.Request.PodNamespace, job.Details.PVClaimName); err != nil {
			log.Printf("Migration %s: checkpoint PVC cleanup failed: %v", job.ID, err)
		} else {
			log.Printf("Migration %s: checkpoint PVC %s deleted", job.ID, job.Details.PVClaimName)
		}
	}

	// 로컬 임시 경로 정리 (output stage는 보존)
	tempPath := filepath.Join("/tmp/ai-storage-migration", job.ID)
	for _, stage := range []string{stageDecode, stageFilter} {
		stagePath := filepath.Join(tempPath, stage)
		if err := os.RemoveAll(stagePath); err != nil {
			return fmt.Errorf("failed to remove stage temp path %s: %w", stagePath, err)
		}
	}
	return nil
}

// captureContainerStates analyzes current container states and collects resource metrics
func (mc *MigrationController) captureContainerStates(job *MigrationJob) error {
	ctx := job.ctx

	// Get current pod
	pod, err := mc.k8sClient.GetPod(ctx, job.Request.PodNamespace, job.Request.PodName)
	if err != nil {
		return fmt.Errorf("failed to get pod: %w", err)
	}
	if err := mc.validateMigrationTargetPod(job, pod); err != nil {
		return err
	}

	// Analyze container states
	containerStates, err := mc.k8sClient.GetPodContainerStates(ctx, pod)
	if err != nil {
		return fmt.Errorf("failed to analyze container states: %w", err)
	}

	mc.migrationsMux.Lock()
	job.Details.ContainerStates = containerStates
	mc.migrationsMux.Unlock()

	// Collect original resource metrics
	metrics, err := mc.k8sClient.GetPodMetrics(ctx, job.Request.PodNamespace, job.Request.PodName)
	if err != nil {
		log.Printf("Warning: Failed to collect original metrics: %v", err)
		// Create default metrics if collection fails
		metrics = &types.ResourceUsage{
			CPUUsage:    0,
			MemoryUsage: 0,
			Timestamp:   time.Now(),
		}
	}

	mc.migrationsMux.Lock()
	job.Details.OriginalResources = metrics
	mc.migrationsMux.Unlock()

	// Count containers that should be migrated
	shouldMigrate := 0
	for _, state := range containerStates {
		if state.ShouldMigrate {
			shouldMigrate++
		}
	}

	log.Printf("Migration %s: %d/%d containers will be migrated",
		job.ID, shouldMigrate, len(containerStates))
	return mc.persistMigrationJob(job)
}

// createCheckpoint creates a PVC for storing container state
func (mc *MigrationController) createCheckpoint(job *MigrationJob) (string, error) {
	ctx := job.ctx

	// PVC 이름에 job.ID(=migration-<uuid8자>)를 포함해 유니크를 보장한다.
	// WHY: 과거엔 초 단위 time.Now().Unix() 만 사용해, 같은 Pod 에 대한 동시
	//      마이그레이션(예: forecaster 가 cpu/memory 정책을 같은 초에 생성)이
	//      동일 PVC 이름을 만들어 "persistentvolumeclaims ... already exists" 로
	//      두 번째가 실패했다. job.ID 는 UUID 기반이라 동시 실행도 충돌하지 않는다.
	uniqueSuffix := strings.TrimPrefix(job.ID, "migration-")
	checkpointName := fmt.Sprintf("checkpoint-%s-%s", job.Request.PodName, uniqueSuffix)
	// DNS-1123(라벨 63자, 이름 253자) 보호: 너무 길면 PodName 을 잘라 안전화한다.
	if len(checkpointName) > 253 {
		maxPod := 253 - len("checkpoint--") - len(uniqueSuffix)
		if maxPod < 0 {
			maxPod = 0
		}
		pod := job.Request.PodName
		if len(pod) > maxPod {
			pod = pod[:maxPod]
		}
		checkpointName = fmt.Sprintf("checkpoint-%s-%s", pod, uniqueSuffix)
	}

	err := mc.k8sClient.CreatePersistentVolumeClaim(ctx, job.Request.PodNamespace, checkpointName, mc.checkpointSize)
	if err != nil {
		if apierrors.IsAlreadyExists(err) || strings.Contains(strings.ToLower(err.Error()), "already exists") {
			log.Printf("Migration %s: Reusing checkpoint PVC %s after recovery", job.ID, checkpointName)
			return checkpointName, nil
		}
		return "", fmt.Errorf("failed to create checkpoint PVC: %w", err)
	}

	log.Printf("Migration %s: Created checkpoint PVC %s", job.ID, checkpointName)
	return checkpointName, nil
}

func (mc *MigrationController) executeStagePipeline(job *MigrationJob, checkpointPVC string) error {
	ctx := job.ctx
	if migrationStageCompleted(job.Details, stageOutput) {
		return nil
	}
	originalPod, err := mc.k8sClient.GetPod(ctx, job.Request.PodNamespace, job.Request.PodName)
	if err != nil {
		return fmt.Errorf("failed to get original pod for stage pipeline: %w", err)
	}
	if err := mc.validateMigrationTargetPod(job, originalPod); err != nil {
		return err
	}

	stagePlan := buildStagePlan(resolveRequestedStage(job.Request, originalPod))
	if len(stagePlan) == 0 {
		return fmt.Errorf("empty stage plan")
	}

	tempRoot := filepath.Join("/tmp/ai-storage-migration", job.ID)
	if err := os.MkdirAll(tempRoot, 0o755); err != nil {
		return fmt.Errorf("failed to create migration temp root: %w", err)
	}
	shardIdx, shardCnt := shardInfoFromPod(originalPod)

	for i, stage := range stagePlan {
		if migrationStageCompleted(job.Details, stage) {
			continue
		}
		stagePath := stagePathFor(stage)
		if err := os.MkdirAll(filepath.Join(tempRoot, stage), 0o755); err != nil {
			return fmt.Errorf("failed to create stage temp dir: %w", err)
		}

		if !migrationStageStarted(job.Details, stage) {
			if err := mc.recordStageTransition(job, stage, "started", stagePath, ""); err != nil {
				return err
			}
		}

		stagePod := originalPod.DeepCopy()
		if stagePod.Annotations == nil {
			stagePod.Annotations = map[string]string{}
		}
		stagePod.Annotations["ai-storage.keti/stage"] = stage
		stagePod.Annotations["ai-storage.keti/stage-path"] = stagePath
		stagePod.Annotations["ai-storage.keti/shard-index"] = strconv.Itoa(shardIdx)
		stagePod.Annotations["ai-storage.keti/shard-count"] = strconv.Itoa(shardCnt)
		stagePod.Annotations["migration.ai-storage/id"] = job.ID
		actionID, traceID, targetUID := mc.migrationPodIdentity(job)
		if actionID != "" {
			stagePod.Annotations["migration.ai-storage/action-id"] = actionID
		}
		if traceID != "" {
			stagePod.Annotations["migration.ai-storage/trace-id"] = traceID
		}
		if targetUID != "" {
			stagePod.Annotations["migration.ai-storage/target-uid"] = targetUID
		}

		newPod, err := mc.findRecoveredStagePod(job, stage)
		if err != nil {
			return err
		}
		if newPod == nil {
			newPod, err = mc.createOptimizedPod(job, stagePod, checkpointPVC, stagePath)
			if err != nil {
				_ = mc.recordStageTransition(job, stage, "failed", stagePath, err.Error())
				return fmt.Errorf("stage %s pod create failed: %w", stage, err)
			}
		}
		mc.migrationsMux.Lock()
		job.Details.NewPodName = newPod.Name
		mc.migrationsMux.Unlock()
		if err := mc.persistMigrationJob(job); err != nil {
			return fmt.Errorf("persist stage pod state: %w", err)
		}
		if err := mc.waitForStageCompletion(job, newPod, stage, filepath.Join(tempRoot, stage)); err != nil {
			_ = mc.recordStageTransition(job, stage, "failed", stagePath, err.Error())
			return fmt.Errorf("stage %s completion failed: %w", stage, err)
		}
		if stage == stageOutput {
			// 2PC COMMIT: the moved workload is admitted and runs on the reserved node.
			if err := mc.commitMigrationReservation(job, newPod); err != nil {
				_ = mc.recordStageTransition(job, stage, "failed", stagePath, err.Error())
				return err
			}
		}
		if err := mc.recordStageTransition(job, stage, "completed", stagePath, fmt.Sprintf("pod=%s", newPod.Name)); err != nil {
			return err
		}
		if stage != stageOutput {
			if err := mc.deleteStageWorkload(ctx, newPod); err != nil {
				return fmt.Errorf("stage %s transition delete failed for pod %s: %w", stage, newPod.Name, err)
			}
			log.Printf("Migration %s: stage transition %s -> next (deleted pod %s)", job.ID, stage, newPod.Name)
		}

		if i > 0 {
			prev := stagePlan[i-1]
			if prev != stageOutput {
				prevPath := filepath.Join(tempRoot, prev)
				if err := os.RemoveAll(prevPath); err != nil {
					return fmt.Errorf("stage %s cleanup failed: %w", prev, err)
				}
				log.Printf("Migration %s: stage cleanup done for %s (%s)", job.ID, prev, prevPath)
			}
		}
	}
	return nil
}

func migrationStageStarted(details *types.MigrationDetails, stage string) bool {
	if details == nil {
		return false
	}
	for _, transition := range details.StageHistory {
		if transition.Stage == stage && transition.Status == "started" {
			return true
		}
	}
	return false
}

func migrationStageCompleted(details *types.MigrationDetails, stage string) bool {
	if details == nil {
		return false
	}
	for _, transition := range details.StageHistory {
		if transition.Stage == stage && transition.Status == "completed" {
			return true
		}
	}
	return false
}

func (mc *MigrationController) findRecoveredStagePod(job *MigrationJob, stage string) (*corev1.Pod, error) {
	if mc == nil || mc.k8sClient == nil || mc.k8sClient.Clientset() == nil || job == nil || job.Request == nil {
		return nil, fmt.Errorf("migration recovery Kubernetes client is not configured")
	}
	actionID, _, targetUID := mc.migrationPodIdentity(job)
	mc.migrationsMux.RLock()
	newPodName := ""
	if job.Details != nil {
		newPodName = job.Details.NewPodName
	}
	mc.migrationsMux.RUnlock()
	if newPodName != "" {
		pod, err := mc.k8sClient.Clientset().CoreV1().Pods(job.Request.PodNamespace).Get(job.ctx, newPodName, metav1.GetOptions{})
		if err == nil && (recoveredStagePodMatches(pod, job.ID, actionID, targetUID, stage) || legacyStagePodMatches(pod, job, actionID, targetUID, stage)) {
			return pod, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("get recovered stage pod: %w", err)
		}
	}
	pods, err := mc.k8sClient.Clientset().CoreV1().Pods(job.Request.PodNamespace).List(job.ctx, metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	if err != nil {
		return nil, fmt.Errorf("list recovered stage pods: %w", err)
	}
	legacyCandidates := make([]*corev1.Pod, 0, 1)
	for index := range pods.Items {
		pod := &pods.Items[index]
		if recoveredStagePodMatches(pod, job.ID, actionID, targetUID, stage) {
			return pod.DeepCopy(), nil
		}
		if legacyStagePodMatches(pod, job, actionID, targetUID, stage) {
			legacyCandidates = append(legacyCandidates, pod.DeepCopy())
		}
	}
	if len(legacyCandidates) == 1 {
		return legacyCandidates[0], nil
	}
	if len(legacyCandidates) > 1 {
		return nil, fmt.Errorf("multiple legacy stage pods found for migration %s stage %s", job.ID, stage)
	}
	return nil, nil
}

func recoveredStagePodMatches(pod *corev1.Pod, migrationID, actionID, targetUID, stage string) bool {
	if pod == nil || pod.Annotations["migration.ai-storage/id"] != migrationID || pod.Annotations["ai-storage.keti/stage"] != stage {
		return false
	}
	if actionID != "" && pod.Annotations["migration.ai-storage/action-id"] != actionID {
		return false
	}
	if targetUID != "" && pod.Annotations["migration.ai-storage/target-uid"] != targetUID {
		return false
	}
	return true
}

func legacyStagePodMatches(pod *corev1.Pod, job *MigrationJob, actionID, targetUID, stage string) bool {
	if pod == nil || job == nil || job.Request == nil || actionID == "" || targetUID == "" || pod.Annotations["migration.ai-storage/id"] != "" {
		return false
	}
	return pod.Annotations["ai-storage.keti/stage"] == stage &&
		pod.Annotations["migration.ai-storage/action-id"] == actionID &&
		pod.Annotations["migration.ai-storage/target-uid"] == targetUID &&
		pod.Labels["migration.ai-storage/original-pod"] == job.Request.PodName &&
		pod.Labels["migration.ai-storage/target-node"] == job.Request.TargetNode
}

func (mc *MigrationController) migrationPodIdentity(job *MigrationJob) (string, string, string) {
	mc.migrationsMux.RLock()
	defer mc.migrationsMux.RUnlock()
	targetUID := ""
	if job != nil && job.TargetRef != nil {
		targetUID = string(job.TargetRef.UID)
	}
	if job == nil {
		return "", "", targetUID
	}
	return job.ActionID, job.TraceID, targetUID
}

func (mc *MigrationController) validateMigrationTargetPod(job *MigrationJob, pod *corev1.Pod) error {
	if job == nil || pod == nil {
		return fmt.Errorf("migration target pod is required")
	}
	mc.migrationsMux.RLock()
	reference := cloneMigrationTargetReference(job.TargetRef)
	mc.migrationsMux.RUnlock()
	if reference == nil || reference.UID == "" {
		return nil
	}
	if strings.EqualFold(reference.Kind, "Job") {
		owner := k8s.ControllerOwnerRef(pod)
		if owner == nil || !strings.EqualFold(owner.Kind, "Job") || owner.UID != reference.UID {
			return fmt.Errorf("migration target Job UID changed: expected=%s", reference.UID)
		}
		return nil
	}
	if pod.UID != reference.UID {
		return fmt.Errorf("migration target Pod UID changed: expected=%s actual=%s", reference.UID, pod.UID)
	}
	return nil
}

// createOptimizedPod creates a staged optimized pod.
func (mc *MigrationController) createOptimizedPod(job *MigrationJob, originalPod *corev1.Pod, checkpointPVC string, stagePath string) (*corev1.Pod, error) {
	ctx := job.ctx
	stage := originalPod.Annotations["ai-storage.keti/stage"]
	podName := migrationStagePodName(job.ID, stage)
	sourcePod := podWithPolicyAnnotations(originalPod, job.Request)
	original, err := mc.originalKueueJob(ctx, job)
	if err != nil {
		return nil, err
	}
	var newPod *corev1.Pod
	if original != nil {
		// Kueue A: the moved training stays under Kueue (moved Kueue Job, admitted inside the same quota).
		newPod, err = mc.createKueueStagePod(job, original, sourcePod, checkpointPVC, stagePath, podName)
		if err != nil {
			return nil, err
		}
	} else {
		reservationID, _ := mc.reservationID(job)
		var extra map[string]string
		if reservationID != "" {
			extra = map[string]string{k8s.ReservationPodLabel: reservationID}
		}
		newPod, err = mc.k8sClient.CreateOptimizedPodOnceWithLabels(ctx, sourcePod, job.Request.TargetNode, job.Details.ContainerStates, checkpointPVC, stagePath, podName, extra)
		if err != nil {
			return nil, fmt.Errorf("failed to create optimized pod: %w", err)
		}
	}
	actionID, _, targetUID := mc.migrationPodIdentity(job)
	if !recoveredStagePodMatches(newPod, job.ID, actionID, targetUID, stage) {
		return nil, fmt.Errorf("existing stage pod identity conflict: pod=%s migration=%s stage=%s", newPod.Name, job.ID, stage)
	}

	log.Printf("Migration %s: Created optimized pod %s on node %s",
		job.ID, newPod.Name, job.Request.TargetNode)

	// Best-effort: Pod 배치 결과를 Gluesys에 전달
	log.Printf("[KETI->storage-backend] Requesting ReportPodPlacement hint (outcome logged by the storage backend adapter) pod=%s node=%s", newPod.Name, job.Request.TargetNode)
	mc.notifyMantaPodPlacement(newPod.Name, job.Request.PodNamespace, job.Request.TargetNode)

	return newPod, nil
}

// podWithPolicyAnnotations는 MigrationRequest.PolicyAnnotations(keti.apollo/trace-id 등 P#추적용
// 애노테이션)를 원본 Pod 애노테이션에 병합한 복사본을 반환한다(원본 객체는 변경하지 않는다).
// k8s/client.go의 buildOptimizedPodSpec이 Pod.Annotations를 그대로 optimized pod에 복사하므로,
// 여기서 미리 병합해야 추적 애노테이션이 optimized pod에도 반영된다.
func podWithPolicyAnnotations(originalPod *corev1.Pod, req *types.MigrationRequest) *corev1.Pod {
	if originalPod == nil || req == nil || len(req.PolicyAnnotations) == 0 {
		return originalPod
	}
	copied := originalPod.DeepCopy()
	if copied.Annotations == nil {
		copied.Annotations = map[string]string{}
	}
	for key, value := range req.PolicyAnnotations {
		copied.Annotations[key] = value
	}
	return copied
}

func migrationStagePodName(migrationID, stage string) string {
	digest := sha256.Sum256([]byte(migrationID + "\x00" + stage))
	return fmt.Sprintf("keti-migration-%x-%s", digest[:10], stage)
}

// deleteOriginalPod removes the original workload from the source node after the migrated pod
// is running on the target.
//
// Owner-aware cleanup uses job.OwnerRef, captured once at job creation, so it does NOT depend on
// a second (fallible) pod fetch here. This is deliberate: a Job-owned pod is deleted by deleting
// its owning Job (cascade), which prevents the Job (backoffLimit default 6) from recreating a
// fresh pod and reintroducing the "resurrected original + duplicate" failure this path prevents.
// If cleanup re-fetched the pod and that GetPod hit a transient error, it would silently fall
// through to a plain pod delete and trigger exactly that recreate — so we rely on the cached ref
// instead. Non-Job controllers are rejected before migration and never reach here; bare pods
// (OwnerRef nil) run standalone from the checkpoint, so their original pod is deleted directly.
func (mc *MigrationController) deleteOriginalPod(job *MigrationJob) error {
	ctx := job.ctx
	mc.migrationsMux.RLock()
	targetReference := cloneMigrationTargetReference(job.TargetRef)
	mc.migrationsMux.RUnlock()
	if targetReference == nil || targetReference.UID == "" {
		return fmt.Errorf("original target UID is unavailable; refusing name-only deletion")
	}

	if k8s.IsMigratableController(job.OwnerRef) {
		current, err := mc.k8sClient.Clientset().BatchV1().Jobs(job.Request.PodNamespace).Get(ctx, job.OwnerRef.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read owning Job %s before deletion: %w", job.OwnerRef.Name, err)
		}
		if current.UID != targetReference.UID {
			return fmt.Errorf("owning Job UID changed: expected=%s actual=%s", targetReference.UID, current.UID)
		}
		if err := mc.k8sClient.DeleteJobIfUID(ctx, job.Request.PodNamespace, job.OwnerRef.Name, targetReference.UID); err != nil {
			return fmt.Errorf("failed to delete owning Job %s: %w", job.OwnerRef.Name, err)
		}
		log.Printf("Migration %s: deleted owning Job %s (original pod %s cascaded)",
			job.ID, job.OwnerRef.Name, job.Request.PodName)
		return nil
	}

	current, err := mc.k8sClient.Clientset().CoreV1().Pods(job.Request.PodNamespace).Get(ctx, job.Request.PodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read original pod before deletion: %w", err)
	}
	if current.UID != targetReference.UID {
		return fmt.Errorf("original Pod UID changed: expected=%s actual=%s", targetReference.UID, current.UID)
	}
	if err := mc.k8sClient.DeletePodIfUID(ctx, job.Request.PodNamespace, job.Request.PodName, targetReference.UID); err != nil {
		return fmt.Errorf("failed to delete original pod: %w", err)
	}
	log.Printf("Migration %s: Deleted original pod %s", job.ID, job.Request.PodName)
	return nil
}

// collectPostMigrationMetrics collects resource usage after migration
func (mc *MigrationController) collectPostMigrationMetrics(job *MigrationJob) error {
	if mc.postMetricWait > 0 {
		timer := time.NewTimer(mc.postMetricWait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-job.ctx.Done():
			return job.ctx.Err()
		}
	}

	if job.Details.NewPodName == "" {
		mc.applyOptimizedMetrics(job, nil, fmt.Errorf("new pod name not available"))
		return nil
	}

	metrics, err := mc.k8sClient.GetPodMetrics(job.ctx, job.Request.PodNamespace, job.Details.NewPodName)
	mc.applyOptimizedMetrics(job, metrics, err)
	return nil
}

// applyOptimizedMetrics records the optimized pod's measured resource usage on the job.
// If measurement is unavailable, OptimizedResources is left nil so that savings are
// reported as unmeasured rather than fabricated.
func (mc *MigrationController) applyOptimizedMetrics(job *MigrationJob, metrics *types.ResourceUsage, err error) {
	if err != nil || metrics == nil {
		// Measurement unavailable: leave OptimizedResources nil so that resource savings
		// are reported as unmeasured rather than fabricated. (This previously synthesized a
		// 50% CPU / 60% memory figure from the original usage, which misrepresented the
		// result whenever metrics-server was unavailable.)
		log.Printf("Migration %s: optimized pod metrics unavailable; savings left unmeasured (%v)", job.ID, err)
		return
	}
	mc.migrationsMux.Lock()
	job.Details.OptimizedResources = metrics
	mc.migrationsMux.Unlock()
	if persistErr := mc.persistMigrationJob(job); persistErr != nil {
		log.Printf("Migration %s optimized metrics persistence failed: %v", job.ID, persistErr)
	}
	log.Printf("Migration %s: Collected optimized metrics - CPU: %.2f cores, Memory: %d bytes",
		job.ID, metrics.CPUUsage, metrics.MemoryUsage)
}

// Helper methods

func resolveRequestedStage(req *types.MigrationRequest, pod *corev1.Pod) string {
	if req != nil && strings.TrimSpace(req.Stage) != "" {
		return strings.ToLower(strings.TrimSpace(req.Stage))
	}
	if pod != nil && pod.Annotations != nil {
		if s := strings.TrimSpace(pod.Annotations["ai-storage.keti/stage"]); s != "" {
			return strings.ToLower(s)
		}
	}
	return stageDecode
}

func buildStagePlan(start string) []string {
	switch strings.ToLower(strings.TrimSpace(start)) {
	case stageFilter:
		return []string{stageFilter, stageOutput}
	case stageOutput:
		return []string{stageOutput}
	default:
		return []string{stageDecode, stageFilter, stageOutput}
	}
}

func stagePathFor(stage string) string {
	switch stage {
	case stageDecode:
		return "/data"
	case stageFilter:
		return "/cache"
	case stageOutput:
		return "/output"
	default:
		return "/data"
	}
}

func shardInfoFromPod(pod *corev1.Pod) (int, int) {
	idx, cnt := 0, 1
	if pod == nil {
		return idx, cnt
	}
	readInt := func(v string) (int, bool) {
		if strings.TrimSpace(v) == "" {
			return 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	if pod.Labels != nil {
		if v, ok := pod.Labels["apps.kubernetes.io/pod-index"]; ok {
			if n, ok := readInt(v); ok && n >= 0 {
				idx = n
			}
		}
		if v, ok := pod.Labels["ai-storage.keti/shard-index"]; ok {
			if n, ok := readInt(v); ok && n >= 0 {
				idx = n
			}
		}
		if v, ok := pod.Labels["ai-storage.keti/shard-count"]; ok {
			if n, ok := readInt(v); ok && n > 0 {
				cnt = n
			}
		}
	}
	if pod.Annotations != nil {
		if v := pod.Annotations["ai-storage.keti/shard-index"]; v != "" {
			if n, ok := readInt(v); ok && n >= 0 {
				idx = n
			}
		}
		if v := pod.Annotations["ai-storage.keti/shard-count"]; v != "" {
			if n, ok := readInt(v); ok && n > 0 {
				cnt = n
			}
		}
	}
	return idx, cnt
}

// stageContainerHardFailures는 컨테이너가 비정상 종료(exitCode!=0)된 경우 오류를 반환한다.
func stageContainerHardFailures(current *corev1.Pod) error {
	if current == nil {
		return nil
	}
	for _, st := range current.Status.ContainerStatuses {
		if st.State.Terminated != nil && st.State.Terminated.ExitCode != 0 {
			return fmt.Errorf("container %s terminated with exitCode=%d reason=%s",
				st.Name, st.State.Terminated.ExitCode, st.State.Terminated.Reason)
		}
	}
	return nil
}

// isExecUnsupportedErr는 컨테이너 안에서 명령 exec 자체가 불가능함을 뜻하는 에러인지 판별한다.
// distroless 이미지(argo workflow-controller 등)에는 /bin/sh·mkdir·touch가 없어 exec이 항상 실패하므로,
// 이런 에러는 재시도해도 영원히 성공하지 못한다. 일시적/네트워크성 에러와 구분해 호출부에서 다르게 처리한다.
func isExecUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"executable file not found",
		"no such file or directory",
		"exec format error",
		"oci runtime exec failed",
		"failed to exec in container",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// decodeOrFilterStageRunningComplete는 decode/filter 단계 완료 여부를 판별한다.
//
// 장시간 실행형 워크로드는 PodSucceeded/전 컨테이너 Terminated(exit 0) 조건을 만족하지 못하므로,
// Pod가 Running이고 스펙의 모든 컨테이너가 (Running+Ready) 또는 (exit 0으로 정상 종료)인 경우 완료로 본다.
func decodeOrFilterStageRunningComplete(current *corev1.Pod) bool {
	if current == nil || current.Status.Phase != corev1.PodRunning {
		return false
	}
	if len(current.Status.ContainerStatuses) < len(current.Spec.Containers) {
		return false
	}
	for _, c := range current.Spec.Containers {
		var st *corev1.ContainerStatus
		for i := range current.Status.ContainerStatuses {
			if current.Status.ContainerStatuses[i].Name == c.Name {
				st = &current.Status.ContainerStatuses[i]
				break
			}
		}
		if st == nil {
			return false
		}
		switch {
		case st.State.Running != nil:
			if !st.Ready {
				return false
			}
		case st.State.Terminated != nil && st.State.Terminated.ExitCode == 0:
			// 일회성 컨테이너가 이미 정상 종료된 경우 허용
		default:
			return false
		}
	}
	return true
}

func (mc *MigrationController) waitForStageCompletion(job *MigrationJob, pod *corev1.Pod, stage string, stageTempPath string) error {
	if pod == nil {
		return fmt.Errorf("nil stage pod")
	}
	timeout := stageTimeout(job)
	deadline := time.Now().Add(timeout)
	log.Printf("Migration %s: stage=%s waiting for completion (timeout=%s, pod=%s)", job.ID, stage, timeout.String(), pod.Name)

	outputMarkerTouched := false
	mountEvidenceDone := false

	for time.Now().Before(deadline) {
		select {
		case <-job.ctx.Done():
			return job.ctx.Err()
		default:
		}

		current, err := mc.k8sClient.GetPod(job.ctx, pod.Namespace, pod.Name)
		if err != nil {
			return fmt.Errorf("get stage pod %s: %w", pod.Name, err)
		}
		// v2.13: 이 이동이 곧 "이동 직전 마운트 확인"이다. 마운트가 안 되면 stage timeout 까지 기다리지 않고
		// 바로 실패로 끝내고(목적지를 다시 고를 수 있게) 결과를 노드 라벨·허브에 남긴다.
		if !mountEvidenceDone {
			if err := mc.checkStageMountEvidence(job, current, &mountEvidenceDone); err != nil {
				return err
			}
		}
		if current.Status.Phase == corev1.PodFailed {
			return fmt.Errorf("pod failed: reason=%s message=%s", current.Status.Reason, current.Status.Message)
		}
		if current.Status.Phase == corev1.PodSucceeded {
			log.Printf("Migration %s: stage=%s completed by pod phase Succeeded (pod=%s)", job.ID, stage, pod.Name)
			return nil
		}

		if err := stageContainerHardFailures(current); err != nil {
			return err
		}

		// decode/filter는 output과 달리 _SUCCESS가 없고, 장시간 Running 컨테이너도 정상이므로 Ready 기반으로 완료를 본다.
		if stage == stageDecode || stage == stageFilter {
			if decodeOrFilterStageRunningComplete(current) {
				log.Printf("Migration %s: stage=%s completed by Running and all containers Ready (pod=%s)", job.ID, stage, pod.Name)
				return nil
			}
		}

		// output은 Pod 내부 stage 경로의 _SUCCESS를 본다(오케스트레이터 호스트 /tmp 경로와 Pod 볼륨은 다름).
		if stage == stageOutput && len(current.Spec.Containers) > 0 {
			successInPod := filepath.Join(stagePathFor(stageOutput), "_SUCCESS")
			c0 := current.Spec.Containers[0].Name
			if ok, err := mc.k8sClient.FileExistsInPod(job.ctx, current.Namespace, current.Name, c0, successInPod); err != nil {
				log.Printf("Migration %s: stage=%s _SUCCESS check error (ignored for retry): %v", job.ID, stage, err)
			} else if ok {
				log.Printf("Migration %s: stage=%s completed by success file in pod %s (container=%s)", job.ID, stage, successInPod, c0)
				return nil
			}
			// 워크로드가 마커를 쓰지 않는 경우(예: sleep)에도 stage 경로가 마운트되면 오케스트레이터가 마커를 남긴다.
			if !outputMarkerTouched && decodeOrFilterStageRunningComplete(current) {
				if err := mc.k8sClient.TouchPathInPod(job.ctx, current.Namespace, current.Name, c0, successInPod); err != nil {
					// distroless 등 shell/mkdir/touch가 없는 이미지에서는 exec 자체가 불가능하다.
					// 이 경우 워크로드는 이미 Running·전 컨테이너 Ready(위 조건)이므로 decode/filter와
					// 동일하게 Ready 기반으로 stage 완료를 인정한다. exec 불가가 아닌 일시적 에러는 재시도 유지.
					if isExecUnsupportedErr(err) {
						log.Printf("Migration %s: stage=%s marker unwritable (distroless?), completing on Ready (pod=%s): %v", job.ID, stage, pod.Name, err)
						return nil
					}
					log.Printf("Migration %s: stage=%s could not write _SUCCESS in pod yet: %v", job.ID, stage, err)
				} else {
					outputMarkerTouched = true
					log.Printf("Migration %s: stage=%s wrote _SUCCESS in pod at %s", job.ID, stage, successInPod)
				}
			}
		}

		terminatedOK := true
		terminatedCount := 0
		for _, st := range current.Status.ContainerStatuses {
			if st.State.Terminated == nil {
				terminatedOK = false
				continue
			}
			terminatedCount++
			if st.State.Terminated.ExitCode != 0 {
				return fmt.Errorf("container %s terminated with exitCode=%d reason=%s",
					st.Name, st.State.Terminated.ExitCode, st.State.Terminated.Reason)
			}
		}
		if terminatedCount > 0 && terminatedOK {
			log.Printf("Migration %s: stage=%s completed by all containers terminated successfully (pod=%s)", job.ID, stage, pod.Name)
			return nil
		}

		time.Sleep(3 * time.Second)
	}

	mc.reportMountFailure(job, pod)
	return fmt.Errorf("stage %s timeout after %s (pod=%s)", stage, timeout.String(), pod.Name)
}

// checkStageMountEvidence는 stage 파드의 마운트 결과를 판정해 기록한다(v2.13).
//
//   - FailedMount 이벤트가 있으면: 노드 라벨 fail(v2.9 경로) + 허브 fail 기록 → 즉시 오류를 돌려준다.
//     지금까지는 stage timeout(기본 5분)까지 기다린 뒤에야 같은 결론에 닿았다.
//   - 파드가 Running 이면: 그 파드가 쓰는 PVC 들은 실제로 마운트된 것이므로 허브에 ok 를 남긴다.
//     정책 엔진이 mountEvidence=pending-jit 로 고른 목적지의 근거가 이 기록이다.
//
// 기록 실패는 마이그레이션 결과에 영향을 주지 않는다(로그만 남긴다). done 이 true 가 되면 다시 판정하지 않는다.
func (mc *MigrationController) checkStageMountEvidence(job *MigrationJob, pod *corev1.Pod, done *bool) error {
	if mc == nil || mc.k8sClient == nil || mc.k8sClient.Clientset() == nil || pod == nil || pod.Spec.NodeName == "" {
		return nil
	}
	cs := mc.k8sClient.Clientset()
	// 부하 구간에는 API 응답이 느려진다. 조회 예산을 넉넉히 두고, 허브 기록은 아래에서 별도 컨텍스트로 보낸다
	// (조회에 예산을 다 쓰면 기록이 context deadline 으로 날아간다 — 4.82 run-7 에서 확인).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if obs, err := mountkey.FailedMountKeys(ctx, cs, pod.Namespace, pod.Name); err != nil {
		log.Printf("Migration %s: mount evidence (FailedMount) 조회 실패: %v", job.ID, err)
	} else if len(obs) > 0 {
		*done = true
		mc.reportMountFailure(job, pod)
		mc.submitMountEvidence(ctx, job, pod.Spec.NodeName, obs)
		keys := make([]string, 0, len(obs))
		for _, o := range obs {
			keys = append(keys, o.MountKey)
		}
		return fmt.Errorf("mount check failed on %s: FailedMount for %v (stage pod=%s)", pod.Spec.NodeName, keys, pod.Name)
	}

	if pod.Status.Phase != corev1.PodRunning {
		return nil
	}
	*done = true
	keys, err := mountkey.PodMountKeys(ctx, cs, pod)
	if err != nil {
		log.Printf("Migration %s: mount evidence (PVC 키) 조회 실패: %v", job.ID, err)
		return nil
	}
	now := time.Now().UnixMilli()
	obs := make([]mountkey.Observation, 0, len(keys))
	for _, k := range keys {
		obs = append(obs, mountkey.Observation{MountKey: k, Result: "ok", Method: mountkey.MethodMigrationMount,
			Reason: fmt.Sprintf("%s: stage pod %s Running on %s", job.ID, pod.Name, pod.Spec.NodeName), TsUnixMs: now})
	}
	mc.submitMountEvidence(ctx, job, pod.Spec.NodeName, obs)
	return nil
}

// submitMountEvidence는 관측을 허브에 기록한다(MOUNT_EVIDENCE_HUB_ENABLED=false 면 건너뛴다).
// 호출한 쪽 컨텍스트를 쓰지 않는다: 조회에 시간을 쓴 뒤 남은 예산으로 보내면 부하 구간에 기록이 사라진다.
func (mc *MigrationController) submitMountEvidence(_ context.Context, job *MigrationJob, node string, obs []mountkey.Observation) {
	if len(obs) == 0 || !mountkey.HubEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mountkey.SubmitHubEvidence(ctx, mountkey.HubEndpoint(), node, obs); err != nil {
		log.Printf("Migration %s: mount evidence 허브 기록 실패(node=%s): %v", job.ID, node, err)
		return
	}
	log.Printf("Migration %s: mount evidence → hub node=%s items=%d result=%s", job.ID, node, len(obs), obs[0].Result)
}

// reportMountFailure는 stage 파드가 FailedMount로 기동하지 못했으면 목적지 노드의 마운트 실증 라벨을 fail로 내린다(v2.9).
// policy-engine이 같은 노드를 다시 목적지로 고르지 않게 하는 피드백 경로다. 실패해도 마이그레이션 결과에는 영향 없음.
func (mc *MigrationController) reportMountFailure(job *MigrationJob, pod *corev1.Pod) {
	if mc == nil || mc.k8sClient == nil || mc.k8sClient.Clientset() == nil || pod == nil || pod.Spec.NodeName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := mountkey.ReportMountFailure(ctx, mc.k8sClient.Clientset(), pod.Namespace, pod.Name, pod.Spec.NodeName, job.ID, time.Now())
	if err != nil {
		log.Printf("Migration %s: mount failure feedback failed (node=%s): %v", job.ID, pod.Spec.NodeName, err)
		return
	}
	if len(keys) > 0 {
		log.Printf("Migration %s: target node %s marked mount=fail for %v (FailedMount on %s)", job.ID, pod.Spec.NodeName, keys, pod.Name)
	}
}

func stageTimeout(job *MigrationJob) time.Duration {
	if job == nil || job.Request == nil || job.Request.Timeout <= 0 {
		return 5 * time.Minute
	}
	d := time.Duration(job.Request.Timeout) * time.Second / 3
	if d < 1*time.Minute {
		return 1 * time.Minute
	}
	return d
}

func (mc *MigrationController) recordStageTransition(job *MigrationJob, stage, status, path, msg string) error {
	if job == nil || job.Details == nil {
		return fmt.Errorf("stage transition: invalid migration job")
	}
	now := time.Now()
	mc.migrationsMux.Lock()
	job.Details.CurrentStage = stage
	transition := types.StageTransition{
		Stage:      stage,
		Status:     status,
		Path:       path,
		StartedAt:  now,
		FinishedAt: now,
		Message:    msg,
	}
	job.Details.StageHistory = append(job.Details.StageHistory, transition)
	mc.migrationsMux.Unlock()
	log.Printf("Migration %s: stage=%s status=%s path=%s %s", job.ID, stage, status, path, msg)
	return mc.persistMigrationJob(job)
}

func (mc *MigrationController) updateJobStatus(job *MigrationJob, status types.MigrationStatus) {
	mc.migrationsMux.Lock()
	job.Status = status
	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		log.Printf("Migration %s status persistence failed: %v", job.ID, err)
	}
}

func (mc *MigrationController) failMigration(job *MigrationJob, message string) {
	if job == nil || job.Request == nil {
		log.Printf("Migration failed: invalid job (nil job or request): %s", message)
		return
	}

	currentStage := ""
	if job.Details != nil {
		currentStage = job.Details.CurrentStage
	}
	log.Printf(
		"Migration failed: migration_id=%s namespace=%s workload=%s source_node=%s target_node=%s current_stage=%s error_message=%s",
		job.ID,
		job.Request.PodNamespace,
		job.Request.PodName,
		job.Request.SourceNode,
		job.Request.TargetNode,
		currentStage,
		message,
	)

	mc.migrationsMux.Lock()
	if job.Details == nil {
		job.Details = &types.MigrationDetails{StartTime: time.Now()}
	}
	job.Status = types.MigrationStatusFailed
	job.Details.ErrorMessage = message
	endTime := time.Now()
	job.Details.EndTime = &endTime
	duration := endTime.Sub(job.StartTime)
	job.Details.Duration = &duration
	mc.metrics.FailedMigrations++
	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		log.Printf("Migration %s failure persistence failed: %v", job.ID, err)
	}
	mc.migrationsMux.RLock()
	failed := job.Status == types.MigrationStatusFailed
	mc.migrationsMux.RUnlock()
	if !failed {
		return
	}
	// v2.13: no leaked reservation and no never-admitted moved Kueue Job after a failure/timeout.
	rolledBack := mc.rollbackMovedKueueJob(job)
	mc.releaseMigrationReservation(job, "migration failed: "+message)
	mc.reconcileActionResult(job, message)
	mc.publishOrchestrationResult(job, "fail", message, rolledBack)
	log.Printf("%s", mc.formatResultLogLine(job, "fail"))
}

func (mc *MigrationController) completeMigration(job *MigrationJob) {
	mc.migrationsMux.Lock()
	job.Status = types.MigrationStatusCompleted
	endTime := time.Now()
	job.Details.EndTime = &endTime
	duration := endTime.Sub(job.StartTime)
	job.Details.Duration = &duration

	// Update metrics
	mc.metrics.TotalMigrations++
	mc.metrics.SuccessfulMigrations++

	// Calculate average duration
	if mc.metrics.TotalMigrations > 0 {
		// Simplified average calculation
		mc.metrics.AverageDuration = (mc.metrics.AverageDuration*time.Duration(mc.metrics.TotalMigrations-1) + duration) / time.Duration(mc.metrics.TotalMigrations)
	}

	// Calculate resource savings if we have both metrics
	if job.Details.OriginalResources != nil && job.Details.OptimizedResources != nil {
		cpuSavings := ((job.Details.OriginalResources.CPUUsage - job.Details.OptimizedResources.CPUUsage) / job.Details.OriginalResources.CPUUsage) * 100
		memorySavings := ((float64(job.Details.OriginalResources.MemoryUsage - job.Details.OptimizedResources.MemoryUsage)) / float64(job.Details.OriginalResources.MemoryUsage)) * 100

		mc.metrics.CPUSavings = cpuSavings
		mc.metrics.MemorySavings = memorySavings
	}

	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		log.Printf("Migration %s completion persistence failed: %v", job.ID, err)
	}
	mc.migrationsMux.RLock()
	completed := job.Status == types.MigrationStatusCompleted
	mc.migrationsMux.RUnlock()
	if !completed {
		return
	}
	mc.reconcileActionResult(job, "Migration completed successfully")
	mc.publishOrchestrationResult(job, "success", "", false)
	log.Printf("%s", mc.formatResultLogLine(job, "success"))
}

func (mc *MigrationController) getStatusMessage(status types.MigrationStatus) string {
	switch status {
	case types.MigrationStatusPending:
		return "Migration is pending"
	case types.MigrationStatusRunning:
		return "Migration is in progress"
	case types.MigrationStatusCompleted:
		return "Migration completed successfully"
	case types.MigrationStatusFailed:
		return "Migration failed"
	case types.MigrationStatusCancelled:
		return "Migration was cancelled"
	default:
		return "Unknown status"
	}
}

// buildStatusMessage는 API 응답의 Message를 구성한다.
//
// failed 상태이고 details.error_message가 채워진 경우, generic 문구 대신 그 값을 반환한다.
func (mc *MigrationController) buildStatusMessage(job *MigrationJob) string {
	if job == nil {
		return "Unknown status"
	}
	if job.Status == types.MigrationStatusFailed && job.Details != nil && strings.TrimSpace(job.Details.ErrorMessage) != "" {
		return job.Details.ErrorMessage
	}
	return mc.getStatusMessage(job.Status)
}

// GetMetrics returns current migration metrics
func (mc *MigrationController) GetMetrics() *types.MigrationMetrics {
	mc.migrationsMux.RLock()
	defer mc.migrationsMux.RUnlock()

	// Return a copy of metrics
	metrics := *mc.metrics
	return &metrics
}

// GetStageExecutionPlan은 namespace + run_id + target_stage 기준 계획을 조회한다.
func (mc *MigrationController) GetStageExecutionPlan(namespace, runID, targetStage string) (*types.StageExecutionPlan, error) {
	if mc == nil || mc.planStore == nil {
		return nil, fmt.Errorf("stage execution plan store is not configured")
	}
	plan, ok := mc.planStore.Get(namespace, runID, targetStage)
	if !ok {
		return nil, fmt.Errorf("stage execution plan not found for namespace=%s run_id=%s target_stage=%s", namespace, runID, targetStage)
	}
	return plan, nil
}

// buildDatasetContext builds DatasetContext for a migration job.
func (mc *MigrationController) buildDatasetContext(job *MigrationJob) gluesys.DatasetContext {
	if job == nil || job.Request == nil {
		return gluesys.DatasetContext{}
	}
	datasetName := ""
	if job.Details != nil && job.Details.PVClaimName != "" {
		datasetName = job.Details.PVClaimName
	}
	return gluesys.DatasetContext{
		WorkloadName: job.Request.PodName,
		DatasetName:  datasetName,
		Namespace:    job.Request.PodNamespace,
		NodeName:     job.Request.TargetNode,
		PVCName:      datasetName,
		PVName:       "",
	}
}

// notifyGluesysPrepareDataset sends a best-effort PrepareDataset hint to Gluesys.
func (mc *MigrationController) notifyMantaPrepareDataset(job *MigrationJob) {
	if mc.gluesysClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dctx := mc.buildDatasetContext(job)
		if dctx.DatasetName == "" {
			return
		}
		if err := mc.gluesysClient.PrepareDataset(ctx, dctx); err != nil {
			log.Printf("gluesys PrepareDataset error (migration %s): %v", job.ID, err)
		}
	}()
}

// notifyGluesysPodPlacement sends a best-effort ReportPodPlacement to Gluesys (스케줄링 결과 전달).
func (mc *MigrationController) notifyMantaPodPlacement(podName, namespace, nodeName string) {
	if mc.gluesysClient == nil || podName == "" || nodeName == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dctx := gluesys.DatasetContext{
			WorkloadName: podName,
			DatasetName:  "",
			Namespace:    namespace,
			NodeName:     nodeName,
			PVCName:      "",
			PVName:       "",
		}
		if err := mc.gluesysClient.ReportPodPlacement(ctx, dctx); err != nil {
			log.Printf("gluesys ReportPodPlacement error for pod %s/%s: %v", namespace, podName, err)
		}
	}()
}
