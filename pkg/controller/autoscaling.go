package controller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/servicereplica"
	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
)

// AutoscalingController manages autoscaling for workloads
type AutoscalingController struct {
	k8sClient      K8sClientInterface
	autoscalers    map[string]*AutoscalingJob
	autoscalersMux sync.RWMutex
	metrics        *types.AutoscalingMetrics
	// v2.13 item 7: replicas 변경 효과 판정기(nil 이면 판정 불가 — UNKNOWN + 사유로 기록).
	effectJudge ScalingEffectJudge
	// v2.13 bundle 1: DEGRADED 판정 뒤 replicas_before 로 되돌리는지(SCALING_ROLLBACK_ENABLED, 기본 꺼짐).
	rollbackEnabled bool
}

// ScalingEffectJudge 는 replicas 변경 한 건의 효과를 실측으로 판정한다(operatorfacade.ScalingEffect).
type ScalingEffectJudge interface {
	// CaptureScalingBefore 는 스케일 직전 근거 실측과 워크로드 파드의 trace id(없으면 "-")다.
	CaptureScalingBefore(ctx context.Context, namespace, name, kind string, replicas int32) (types.OperatorEffectSample, string)
	// JudgeScaling 은 scaledAt 뒤 전체 after 구간을 기다려 판정한다(블로킹).
	JudgeScaling(ctx context.Context, namespace, name, kind string, before types.OperatorEffectSample, replicasBefore, replicasAfter int32, scaledAt time.Time) types.OperatorEffectV1
}

// SetScalingEffectJudge 는 효과 판정기를 연결한다.
func (ac *AutoscalingController) SetScalingEffectJudge(j ScalingEffectJudge) {
	ac.autoscalersMux.Lock()
	ac.effectJudge = j
	ac.autoscalersMux.Unlock()
}

// SetRollbackEnabled 는 DEGRADED 판정 뒤 롤백(replicas_before 복원) 스위치다(SCALING_ROLLBACK_ENABLED).
func (ac *AutoscalingController) SetRollbackEnabled(on bool) {
	ac.autoscalersMux.Lock()
	ac.rollbackEnabled = on
	ac.autoscalersMux.Unlock()
}

// AutoscalingJob represents an active autoscaling configuration
type AutoscalingJob struct {
	ID        string
	Request   *types.AutoscalingRequest
	Status    types.AutoscalingStatus
	Details   *types.AutoscalingDetails
	CreatedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc

	// Stabilization tracking
	scaleUpHistory   []scaleRecommendation
	scaleDownHistory []scaleRecommendation

	// effectPending 은 직전 replicas 변경의 after 구간을 판정 중인지다. 그동안 추가 스케일은 보류한다
	// (after 구간이 다음 스케일로 오염되면 판정할 수 없다).
	effectPending bool
}

// scaleRecommendation represents a scaling recommendation with timestamp
type scaleRecommendation struct {
	replicas  int32
	timestamp time.Time
}

// NewAutoscalingController creates a new autoscaling controller
func NewAutoscalingController(k8sClient K8sClientInterface) *AutoscalingController {
	return &AutoscalingController{
		k8sClient:   k8sClient,
		autoscalers: make(map[string]*AutoscalingJob),
		metrics: &types.AutoscalingMetrics{
			TotalAutoscalers:  0,
			ActiveAutoscalers: 0,
		},
	}
}

// CreateAutoscaler creates a new autoscaler for a workload
func (ac *AutoscalingController) CreateAutoscaler(req *types.AutoscalingRequest) (*types.AutoscalingResponse, error) {
	// Validate request
	if err := ac.validateRequest(req); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if req.WorkloadType == "" {
		req.WorkloadType = k8s.WorkloadTypeAuto
	}

	// #9-B 멱등성: workload당 autoscaler 1개만 유지. 같은 namespace/name으로 이미
	// active한 autoscaler가 있으면 새로 만들지 않고 기존 것을 반환한다. (중복 생성 시
	// 여러 autoscaler가 같은 워크로드 replicas를 두고 충돌하고, DeleteAutoscaler가
	// 호출되지 않아 goroutine이 무한 누적 → rate-limit 폭주.)
	ac.autoscalersMux.RLock()
	for _, j := range ac.autoscalers {
		if j.Status == types.AutoscalingStatusActive &&
			j.Request.WorkloadNamespace == req.WorkloadNamespace &&
			j.Request.WorkloadName == req.WorkloadName {
			existing := &types.AutoscalingResponse{
				AutoscalingID: j.ID,
				Status:        j.Status,
				Message:       "Autoscaler already active for workload (reused)",
				Details:       j.Details,
			}
			ac.autoscalersMux.RUnlock()
			log.Printf("Autoscaler %s reused for %s/%s (idempotent)", j.ID, req.WorkloadNamespace, req.WorkloadName)
			return existing, nil
		}
	}
	ac.autoscalersMux.RUnlock()

	// Generate unique autoscaler ID
	autoscalerID := fmt.Sprintf("autoscaler-%s", uuid.New().String()[:8])

	// Create context
	ctx, cancel := context.WithCancel(context.Background())

	job := &AutoscalingJob{
		ID:        autoscalerID,
		Request:   req,
		Status:    types.AutoscalingStatusActive,
		CreatedAt: time.Now(),
		Details: &types.AutoscalingDetails{
			CreatedAt:       time.Now(),
			CurrentReplicas: 0,
			DesiredReplicas: req.MinReplicas,
			ScaleUpCount:    0,
			ScaleDownCount:  0,
			EffectState:     types.EffectStateNoneRecorded,
		},
		ctx:              ctx,
		cancel:           cancel,
		scaleUpHistory:   make([]scaleRecommendation, 0),
		scaleDownHistory: make([]scaleRecommendation, 0),
	}

	// Store autoscaler job
	ac.autoscalersMux.Lock()
	ac.autoscalers[autoscalerID] = job
	ac.metrics.TotalAutoscalers++
	ac.metrics.ActiveAutoscalers++
	ac.autoscalersMux.Unlock()

	// Start autoscaler in background
	go ac.runAutoscaler(job)

	log.Printf("Autoscaler %s created for %s/%s (%s)",
		autoscalerID, req.WorkloadNamespace, req.WorkloadName, req.WorkloadType)

	return &types.AutoscalingResponse{
		AutoscalingID: autoscalerID,
		Status:        types.AutoscalingStatusActive,
		Message:       "Autoscaler created successfully",
		Details:       job.Details,
	}, nil
}

// cloneAutoscalingDetails returns a deep copy of d so callers outside the lock
// cannot race with runAutoscaler which mutates scalar fields (CurrentCPU, etc.)
// and pointer fields (UpdatedAt, LastScaleTime) under autoscalersMux.Lock.
// AutoscalingDetails contains no slices or maps, so a shallow struct copy
// followed by independent copies of the two *time.Time pointer fields is sufficient.
func cloneAutoscalingDetails(d *types.AutoscalingDetails) *types.AutoscalingDetails {
	if d == nil {
		return nil
	}
	c := *d // shallow copy — copies all scalar fields
	if d.UpdatedAt != nil {
		t := *d.UpdatedAt
		c.UpdatedAt = &t
	}
	if d.LastScaleTime != nil {
		t := *d.LastScaleTime
		c.LastScaleTime = &t
	}
	c.Effect = d.Effect.Clone()
	if d.RollbackHold != nil {
		h := *d.RollbackHold
		c.RollbackHold = &h
	}
	return &c
}

// GetAutoscaler returns the status of an autoscaler
func (ac *AutoscalingController) GetAutoscaler(autoscalerID string) (*types.AutoscalingResponse, error) {
	ac.autoscalersMux.RLock()
	job, exists := ac.autoscalers[autoscalerID]
	var details *types.AutoscalingDetails
	var status types.AutoscalingStatus
	var id string
	if exists {
		details = cloneAutoscalingDetails(job.Details)
		status = job.Status
		id = job.ID
	}
	ac.autoscalersMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("autoscaler %s not found", autoscalerID)
	}

	return &types.AutoscalingResponse{
		AutoscalingID: id,
		Status:        status,
		Message:       ac.getStatusMessage(status),
		Details:       details,
	}, nil
}

// DeleteAutoscaler stops and removes an autoscaler
func (ac *AutoscalingController) DeleteAutoscaler(autoscalerID string) error {
	ac.autoscalersMux.Lock()
	job, exists := ac.autoscalers[autoscalerID]
	if !exists {
		ac.autoscalersMux.Unlock()
		return fmt.Errorf("autoscaler %s not found", autoscalerID)
	}

	// Cancel the context to stop the autoscaler
	if job.cancel != nil {
		job.cancel()
	}

	job.Status = types.AutoscalingStatusInactive
	ac.metrics.ActiveAutoscalers--

	delete(ac.autoscalers, autoscalerID)
	ac.autoscalersMux.Unlock()

	log.Printf("Autoscaler %s deleted", autoscalerID)
	return nil
}

// runAutoscaler monitors and scales the workload
func (ac *AutoscalingController) runAutoscaler(job *AutoscalingJob) {
	ticker := time.NewTicker(15 * time.Second) // Check every 15 seconds
	defer ticker.Stop()

	log.Printf("Autoscaler %s started monitoring %s/%s",
		job.ID, job.Request.WorkloadNamespace, job.Request.WorkloadName)

	for {
		select {
		case <-job.ctx.Done():
			log.Printf("Autoscaler %s stopped", job.ID)
			return

		case <-ticker.C:
			// Get current workload status
			currentReplicas, err := ac.getCurrentReplicas(job)
			if err != nil {
				var waitingErr *k8s.WaitingForTargetError
				if errors.As(err, &waitingErr) {
					log.Printf("Autoscaler %s: Waiting for target workload (%v)", job.ID, err)
					continue
				}
				log.Printf("Autoscaler %s: Failed to get current replicas: %v", job.ID, err)
				continue
			}

			// Get current resource utilization (including storage I/O)
			cpuUtil, memUtil, gpuUtil, storageRead, storageWrite, storageIOPS, err := ac.getResourceUtilization(job)
			if err != nil {
				var waitingErr *k8s.WaitingForTargetError
				if errors.As(err, &waitingErr) {
					log.Printf("Autoscaler %s: Waiting for metrics target (%v)", job.ID, err)
					continue
				}
				log.Printf("Autoscaler %s: Failed to get resource utilization: %v", job.ID, err)
				continue
			}

			// Update details
			ac.autoscalersMux.Lock()
			job.Details.CurrentReplicas = currentReplicas
			job.Details.CurrentCPU = cpuUtil
			job.Details.CurrentMemory = memUtil
			job.Details.CurrentGPU = gpuUtil
			job.Details.CurrentStorageReadThroughput = storageRead
			job.Details.CurrentStorageWriteThroughput = storageWrite
			job.Details.CurrentStorageIOPS = storageIOPS
			now := time.Now()
			job.Details.UpdatedAt = &now
			ac.autoscalersMux.Unlock()

			// Decide if scaling is needed (consider all resources including storage I/O)
			desiredReplicas := ac.calculateDesiredReplicas(job, cpuUtil, memUtil, gpuUtil, storageRead, storageWrite, storageIOPS)

			// Apply stabilization window to prevent flapping
			stabilizedReplicas := ac.applyStabilizationWindow(job, currentReplicas, desiredReplicas)

			if stabilizedReplicas < currentReplicas {
				// v2.13 보고서 진동 방지: 줄이는 조치는 최소 유지 10분·해제 기준(사용률 60 % 이하)을 만족할 때만
				ac.autoscalersMux.RLock()
				allowed, why := reduceAllowed(job, time.Now(), cpuUtil, memUtil, os.Getenv)
				ac.autoscalersMux.RUnlock()
				if !allowed {
					log.Printf("Autoscaler %s: scale-down %d -> %d held: %s", job.ID, currentReplicas, stabilizedReplicas, why)
					continue
				}
				log.Printf("Autoscaler %s: scale-down %d -> %d allowed: %s", job.ID, currentReplicas, stabilizedReplicas, why)
			}
			if stabilizedReplicas != currentReplicas {
				ac.applyScale(job, currentReplicas, stabilizedReplicas, desiredReplicas)
			} else if desiredReplicas != currentReplicas {
				// Log when stabilization window prevents scaling
				log.Printf("Autoscaler %s: Scaling from %d to %d replicas delayed by stabilization window",
					job.ID, currentReplicas, desiredReplicas)
			}
		}
	}
}

// applyScale 는 replicas 를 실제로 바꾸고(ScaleWorkload) 성공하면 효과 판정을 시작한다.
// 직전 변경의 판정이 진행 중이면 스케일을 보류하고 false 를 돌려준다.
func (ac *AutoscalingController) applyScale(job *AutoscalingJob, currentReplicas, stabilizedReplicas, desiredReplicas int32) bool {
	ac.autoscalersMux.RLock()
	pending, judge := job.effectPending, ac.effectJudge
	ac.autoscalersMux.RUnlock()
	if pending {
		log.Printf("Autoscaler %s: scale %d -> %d held: effect after-window of the previous scale event is still being measured",
			job.ID, currentReplicas, stabilizedReplicas)
		return false
	}
	if stabilizedReplicas < currentReplicas {
		why, ok := servicereplica.AllowScaleDown(os.Getenv, currentReplicas, stabilizedReplicas)
		if !ok {
			log.Printf("Autoscaler %s: scale %d -> %d held: %s", job.ID, currentReplicas, stabilizedReplicas, why)
			return false
		}
	}
	ac.autoscalersMux.RLock()
	holdOK, holdWhy := rollbackHoldAllows(job, time.Now(), currentReplicas, stabilizedReplicas)
	ac.autoscalersMux.RUnlock()
	if !holdOK {
		log.Printf("Autoscaler %s: scale %d -> %d held: %s", job.ID, currentReplicas, stabilizedReplicas, holdWhy)
		return false
	}
	before, trace := types.OperatorEffectSample{UnavailableReason: "scaling effect judge (metrics.k8s.io) is not configured"}, "-"
	if judge != nil {
		ctx, cancel := context.WithTimeout(job.ctx, 45*time.Second)
		before, trace = judge.CaptureScalingBefore(ctx, job.Request.WorkloadNamespace, job.Request.WorkloadName, job.Request.WorkloadType, currentReplicas)
		cancel()
	}
	if err := ac.scaleWorkload(job, stabilizedReplicas); err != nil {
		log.Printf("Autoscaler %s: Failed to scale workload: %v", job.ID, err)
		return false
	}
	ac.autoscalersMux.Lock()
	job.Details.DesiredReplicas = stabilizedReplicas
	scaleTime := time.Now()
	job.Details.LastScaleTime = &scaleTime
	if stabilizedReplicas > currentReplicas {
		job.Details.ScaleUpCount++
		ac.metrics.TotalScaleUps++
		log.Printf("Autoscaler %s: Scaled UP from %d to %d replicas (desired: %d, stabilized: %d)",
			job.ID, currentReplicas, stabilizedReplicas, desiredReplicas, stabilizedReplicas)
	} else {
		job.Details.ScaleDownCount++
		ac.metrics.TotalScaleDowns++
		log.Printf("Autoscaler %s: Scaled DOWN from %d to %d replicas (desired: %d, stabilized: %d)",
			job.ID, currentReplicas, stabilizedReplicas, desiredReplicas, stabilizedReplicas)
	}
	job.effectPending = true
	job.Details.EffectState = types.EffectStatePending
	ac.autoscalersMux.Unlock()
	go ac.judgeScaleEffect(job, judge, before, trace, currentReplicas, stabilizedReplicas, scaleTime)
	return true
}

// judgeScaleEffect 는 스케일 뒤 효과를 판정해 GET 상태에 노출하고 [P6] scaling 줄을 남긴다.
func (ac *AutoscalingController) judgeScaleEffect(job *AutoscalingJob, judge ScalingEffectJudge, before types.OperatorEffectSample, trace string, replicasBefore, replicasAfter int32, scaledAt time.Time) {
	var eff types.OperatorEffectV1
	if judge == nil {
		now := time.Now()
		b := before
		eff = types.OperatorEffectV1{Operator: "scaling", Effect: types.EffectUnknown, Basis: "unmeasured", Before: &b,
			Verification: types.VerificationUnverified, Reason: before.UnavailableReason, ActedAt: &scaledAt, JudgedAt: &now}
	} else {
		eff = judge.JudgeScaling(job.ctx, job.Request.WorkloadNamespace, job.Request.WorkloadName, job.Request.WorkloadType,
			before, replicasBefore, replicasAfter, scaledAt)
	}
	if eff.TraceID == "" {
		eff.TraceID = trace
	}
	if eff.TraceID == "" {
		eff.TraceID = "-"
	}
	ac.autoscalersMux.RLock()
	rollbackOn := ac.rollbackEnabled
	ac.autoscalersMux.RUnlock()
	if beginRollback(&eff, rollbackOn, ScalingRollbackSwitch) {
		ac.rollbackScale(job, &eff, replicasBefore, replicasAfter)
	}
	ac.autoscalersMux.Lock()
	job.Details.Effect = &eff
	job.Details.EffectState = types.EffectStateJudged
	job.effectPending = false
	ac.autoscalersMux.Unlock()
	log.Printf("trace_id=%s [P6] %s", eff.TraceID, eff.P6Line("succeeded",
		fmt.Sprintf("replicas_before=%d replicas_after=%d workload=%s/%s autoscaler=%s", replicasBefore, replicasAfter,
			job.Request.WorkloadNamespace, job.Request.WorkloadName, job.ID)))
}

// rollbackScale 은 DEGRADED 판정 뒤 replicas 를 스케일 전 값(replicas_before)으로 같은 스케일 경로(ScaleWorkload)로 되돌린다.
// 그 사이 replicas 가 다른 값으로 바뀌었으면(다른 주체·다음 스케일) 덮어쓰지 않고 skipped + 사유로 남긴다.
func (ac *AutoscalingController) rollbackScale(job *AutoscalingJob, eff *types.OperatorEffectV1, replicasBefore, replicasAfter int32) {
	now, err := ac.getCurrentReplicas(job)
	if err != nil {
		setRollback(eff, types.ActionResultRollbackFailed, fmt.Sprintf("current replicas unreadable, not restored: %v", err))
		return
	}
	if now != replicasAfter {
		setRollback(eff, types.ActionResultRollbackSkipped, fmt.Sprintf("replicas changed since the scale (now %d, scaled to %d); replicas_before=%d not restored", now, replicasAfter, replicasBefore))
		return
	}
	if err := ac.scaleWorkload(job, replicasBefore); err != nil {
		setRollback(eff, types.ActionResultRollbackFailed, fmt.Sprintf("restore replicas %d -> %d failed: %v", replicasAfter, replicasBefore, err))
		return
	}
	ac.autoscalersMux.Lock()
	job.Details.DesiredReplicas = replicasBefore
	t := time.Now()
	job.Details.LastScaleTime = &t
	hold := rollbackHoldFor(t, replicasBefore, replicasAfter)
	job.Details.RollbackHold = hold
	ac.autoscalersMux.Unlock()
	setRollback(eff, types.ActionResultRolledBack, fmt.Sprintf("effect DEGRADED; replicas restored %d -> %d (replicas_before)", replicasAfter, replicasBefore))
	log.Printf("Autoscaler %s: rollback after DEGRADED effect: replicas %d -> %d", job.ID, replicasAfter, replicasBefore)
	log.Printf("Autoscaler %s: rollback hold: %s until %s: %s", job.ID, hold.Direction, hold.Until.UTC().Format(time.RFC3339), hold.Reason)
}

// scaleByRatio는 Kubernetes HPA와 같은 규칙이다(v2.13): 비율 = 측정값/목표, 1±0.1 안이면 현재 유지,
// 아니면 ceil(current × 비율). 예전 int32 절삭은 1개 복제가 목표의 125%여도 1을 돌려 확장하지 않았다.
func scaleByRatio(current int32, measured, target float64) int32 {
	if current <= 0 {
		current = 1
	}
	if target <= 0 {
		return current
	}
	ratio := measured / target
	if math.Abs(ratio-1.0) <= 0.1 {
		return current
	}
	return int32(math.Ceil(float64(current) * ratio))
}

// calculateDesiredReplicas calculates the desired number of replicas based on current metrics
// For AI/ML workloads: considers CPU, Memory, GPU, and Storage I/O (critical for data-intensive training)
func (ac *AutoscalingController) calculateDesiredReplicas(job *AutoscalingJob, cpuUtil, memUtil, gpuUtil int32, storageRead, storageWrite, storageIOPS int64) int32 {
	currentReplicas := job.Details.CurrentReplicas
	if currentReplicas == 0 {
		currentReplicas = 1
	}

	var desiredReplicas int32 = currentReplicas
	recommendations := []int32{}

	// Calculate based on CPU if target is set
	if job.Request.TargetCPU > 0 && cpuUtil > 0 {
		cpuDesired := scaleByRatio(currentReplicas, float64(cpuUtil), float64(job.Request.TargetCPU))
		recommendations = append(recommendations, cpuDesired)
	}

	// Calculate based on Memory if target is set
	if job.Request.TargetMemory > 0 && memUtil > 0 {
		memDesired := scaleByRatio(currentReplicas, float64(memUtil), float64(job.Request.TargetMemory))
		recommendations = append(recommendations, memDesired)
	}

	// Calculate based on GPU if target is set
	if job.Request.TargetGPU > 0 && gpuUtil > 0 {
		gpuDesired := scaleByRatio(currentReplicas, float64(gpuUtil), float64(job.Request.TargetGPU))
		recommendations = append(recommendations, gpuDesired)
	}

	// Calculate based on Storage Read Throughput (CRITICAL for AI/ML data loading)
	if job.Request.TargetStorageReadThroughput > 0 && storageRead > 0 {
		storageReadDesired := scaleByRatio(currentReplicas, float64(storageRead), float64(job.Request.TargetStorageReadThroughput))
		recommendations = append(recommendations, storageReadDesired)
		log.Printf("Autoscaler %s: Storage Read %d MB/s (target: %d MB/s) -> %d replicas",
			job.ID, storageRead, job.Request.TargetStorageReadThroughput, storageReadDesired)
	}

	// Calculate based on Storage Write Throughput (for checkpoint saving)
	if job.Request.TargetStorageWriteThroughput > 0 && storageWrite > 0 {
		storageWriteDesired := scaleByRatio(currentReplicas, float64(storageWrite), float64(job.Request.TargetStorageWriteThroughput))
		recommendations = append(recommendations, storageWriteDesired)
	}

	// Calculate based on Storage IOPS (for mixed read/write workloads)
	if job.Request.TargetStorageIOPS > 0 && storageIOPS > 0 {
		iopsDesired := scaleByRatio(currentReplicas, float64(storageIOPS), float64(job.Request.TargetStorageIOPS))
		recommendations = append(recommendations, iopsDesired)
	}

	// Use the maximum recommendation (most conservative for scale-down, most responsive for scale-up)
	if len(recommendations) > 0 {
		desiredReplicas = recommendations[0]
		for _, rec := range recommendations {
			if rec > desiredReplicas {
				desiredReplicas = rec
			}
		}
	}

	// Apply min/max constraints
	if desiredReplicas < job.Request.MinReplicas {
		desiredReplicas = job.Request.MinReplicas
	}
	if desiredReplicas > job.Request.MaxReplicas {
		desiredReplicas = job.Request.MaxReplicas
	}

	// Apply max scale change if policy exists
	if job.Request.ScaleUpPolicy != nil && job.Request.ScaleUpPolicy.MaxScaleChange > 0 {
		if desiredReplicas > currentReplicas {
			maxChange := job.Request.ScaleUpPolicy.MaxScaleChange
			if desiredReplicas-currentReplicas > maxChange {
				desiredReplicas = currentReplicas + maxChange
			}
		}
	}

	if job.Request.ScaleDownPolicy != nil && job.Request.ScaleDownPolicy.MaxScaleChange > 0 {
		if desiredReplicas < currentReplicas {
			maxChange := job.Request.ScaleDownPolicy.MaxScaleChange
			if currentReplicas-desiredReplicas > maxChange {
				desiredReplicas = currentReplicas - maxChange
			}
		}
	}

	return desiredReplicas
}

// applyStabilizationWindow applies stabilization window to prevent flapping
// Returns the stabilized desired replicas based on the scaling history
func (ac *AutoscalingController) applyStabilizationWindow(job *AutoscalingJob, currentReplicas, desiredReplicas int32) int32 {
	now := time.Now()

	// Add current recommendation to history
	recommendation := scaleRecommendation{
		replicas:  desiredReplicas,
		timestamp: now,
	}

	// Determine if scaling up or down
	if desiredReplicas > currentReplicas {
		// Scale up scenario
		job.scaleUpHistory = append(job.scaleUpHistory, recommendation)

		// Get stabilization window (default to 0 if not set)
		stabilizationWindow := int32(0)
		if job.Request.ScaleUpPolicy != nil && job.Request.ScaleUpPolicy.StabilizationWindowSeconds > 0 {
			stabilizationWindow = job.Request.ScaleUpPolicy.StabilizationWindowSeconds
		}

		if stabilizationWindow > 0 {
			// Remove recommendations outside the stabilization window
			cutoffTime := now.Add(-time.Duration(stabilizationWindow) * time.Second)
			validRecommendations := []scaleRecommendation{}
			for _, rec := range job.scaleUpHistory {
				if rec.timestamp.After(cutoffTime) {
					validRecommendations = append(validRecommendations, rec)
				}
			}
			job.scaleUpHistory = validRecommendations

			// For scale up, use the maximum recommended value within the window (more aggressive)
			if len(job.scaleUpHistory) > 0 {
				maxReplicas := job.scaleUpHistory[0].replicas
				for _, rec := range job.scaleUpHistory {
					if rec.replicas > maxReplicas {
						maxReplicas = rec.replicas
					}
				}
				return maxReplicas
			}
		}
	} else if desiredReplicas < currentReplicas {
		// Scale down scenario
		job.scaleDownHistory = append(job.scaleDownHistory, recommendation)

		// Get stabilization window (default to 300 seconds if not set)
		stabilizationWindow := int32(600) // v2.13 보고서: 줄이는 방향 조치 최소 유지 10분
		if job.Request.ScaleDownPolicy != nil && job.Request.ScaleDownPolicy.StabilizationWindowSeconds > 0 {
			stabilizationWindow = job.Request.ScaleDownPolicy.StabilizationWindowSeconds
		}

		// Remove recommendations outside the stabilization window
		cutoffTime := now.Add(-time.Duration(stabilizationWindow) * time.Second)
		validRecommendations := []scaleRecommendation{}
		for _, rec := range job.scaleDownHistory {
			if rec.timestamp.After(cutoffTime) {
				validRecommendations = append(validRecommendations, rec)
			}
		}
		job.scaleDownHistory = validRecommendations

		// For scale down, use the maximum recommended value within the window (more conservative)
		// This prevents premature scale down
		if len(job.scaleDownHistory) > 0 {
			maxReplicas := job.scaleDownHistory[0].replicas
			for _, rec := range job.scaleDownHistory {
				if rec.replicas > maxReplicas {
					maxReplicas = rec.replicas
				}
			}
			return maxReplicas
		}
	} else {
		// No scaling needed, clear histories
		job.scaleUpHistory = []scaleRecommendation{}
		job.scaleDownHistory = []scaleRecommendation{}
	}

	return desiredReplicas
}

// getCurrentReplicas returns the current number of replicas for the workload
func (ac *AutoscalingController) getCurrentReplicas(job *AutoscalingJob) (int32, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	replicas, err := ac.k8sClient.GetWorkloadReplicas(ctx,
		job.Request.WorkloadNamespace,
		job.Request.WorkloadName,
		job.Request.WorkloadType)
	if err != nil {
		return 0, fmt.Errorf("failed to get workload replicas: %w", err)
	}

	return replicas, nil
}

// getResourceUtilization returns current CPU, Memory, GPU, and Storage I/O metrics
func (ac *AutoscalingController) getResourceUtilization(job *AutoscalingJob) (cpu, memory, gpu int32, storageRead, storageWrite, storageIOPS int64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cpuPercent, memoryPercent, gpuPercent, readMBps, writeMBps, iops, err := ac.k8sClient.GetWorkloadPodMetrics(ctx,
		job.Request.WorkloadNamespace,
		job.Request.WorkloadName)
	if err != nil {
		return 0, 0, 0, 0, 0, 0, fmt.Errorf("get workload pod metrics: %w", err)
	}

	return cpuPercent, memoryPercent, gpuPercent, readMBps, writeMBps, iops, nil
}

// scaleWorkload scales the workload to the desired number of replicas
func (ac *AutoscalingController) scaleWorkload(job *AutoscalingJob, desiredReplicas int32) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err := ac.k8sClient.ScaleWorkload(ctx,
		job.Request.WorkloadNamespace,
		job.Request.WorkloadName,
		job.Request.WorkloadType,
		desiredReplicas)
	if err != nil {
		return fmt.Errorf("failed to scale workload: %w", err)
	}

	log.Printf("Successfully scaled %s/%s (%s) to %d replicas",
		job.Request.WorkloadNamespace, job.Request.WorkloadName, job.Request.WorkloadType, desiredReplicas)
	return nil
}

// validateRequest validates the autoscaling request
func (ac *AutoscalingController) validateRequest(req *types.AutoscalingRequest) error {
	if req.WorkloadName == "" {
		return fmt.Errorf("workload_name is required")
	}
	if req.WorkloadNamespace == "" {
		return fmt.Errorf("workload_namespace is required")
	}
	if req.WorkloadType == "" {
		req.WorkloadType = k8s.WorkloadTypeAuto
	}
	if req.MinReplicas < 1 {
		return fmt.Errorf("min_replicas must be at least 1")
	}
	if req.MaxReplicas < req.MinReplicas {
		return fmt.Errorf("max_replicas must be greater than or equal to min_replicas")
	}
	if req.TargetCPU == 0 && req.TargetMemory == 0 && req.TargetGPU == 0 &&
		req.TargetStorageReadThroughput == 0 && req.TargetStorageWriteThroughput == 0 && req.TargetStorageIOPS == 0 {
		return fmt.Errorf("at least one target metric (CPU, Memory, GPU, or Storage I/O) must be specified")
	}
	return nil
}

// getStatusMessage returns a human-readable status message
func (ac *AutoscalingController) getStatusMessage(status types.AutoscalingStatus) string {
	switch status {
	case types.AutoscalingStatusActive:
		return "Autoscaler is active"
	case types.AutoscalingStatusInactive:
		return "Autoscaler is inactive"
	case types.AutoscalingStatusFailed:
		return "Autoscaler failed"
	default:
		return "Unknown status"
	}
}

// GetMetrics returns current autoscaling metrics
func (ac *AutoscalingController) GetMetrics() *types.AutoscalingMetrics {
	ac.autoscalersMux.RLock()
	defer ac.autoscalersMux.RUnlock()

	// Calculate average CPU utilization across all autoscalers
	totalCPU := float64(0)
	activeCount := int64(0)
	for _, job := range ac.autoscalers {
		if job.Status == types.AutoscalingStatusActive && job.Details.CurrentCPU > 0 {
			totalCPU += float64(job.Details.CurrentCPU)
			activeCount++
		}
	}

	avgCPU := float64(0)
	if activeCount > 0 {
		avgCPU = totalCPU / float64(activeCount)
	}

	metrics := *ac.metrics
	metrics.AverageCPUUtilization = avgCPU
	return &metrics
}

// ListAutoscalers returns all autoscalers
func (ac *AutoscalingController) ListAutoscalers() []*types.AutoscalingResponse {
	ac.autoscalersMux.RLock()
	defer ac.autoscalersMux.RUnlock()

	result := make([]*types.AutoscalingResponse, 0, len(ac.autoscalers))
	for _, job := range ac.autoscalers {
		result = append(result, &types.AutoscalingResponse{
			AutoscalingID: job.ID,
			Status:        job.Status,
			Message:       ac.getStatusMessage(job.Status),
			Details:       cloneAutoscalingDetails(job.Details),
		})
	}
	return result
}

// reducingHold / releaseUtilMax 는 보고서 진동 방지 값이다(줄이는 방향 조치 최소 유지 10분, 해제 기준 사용률 60 % 이하).
const (
	reducingHold          = 10 * time.Minute
	defaultReleaseUtilMax = 60
)

// 롤백 뒤 보류 방향(types.ScalingRollbackHold.Direction).
const (
	ScalingHoldScaleUp   = "scale_up"
	ScalingHoldScaleDown = "scale_down"
)

// rollbackHoldFor 는 롤백(replicasAfter -> replicasBefore) 뒤 보류다. 길이는 보고서 "줄이는 조치 최소 유지 10분"과
// 같은 reducingHold 다(새 기본값·env 없음). 두 보류의 조합:
//   - scale-up 롤백(늘렸다가 줄여 되돌림): 다시 늘리기 = 이 보류(scale_up, 10분), 더 줄이기 = reduceAllowed
//     (롤백이 LastScaleTime 을 갱신하므로 10분 + 해제 기준 60 %).
//   - scale-down 롤백(줄였다가 늘려 되돌림): 다시 줄이기 = 이 보류(scale_down, 10분)와 reduceAllowed 가 함께 막는다.
//     더 늘리기는 보류하지 않는다(평소 안정화 구간 규칙).
func rollbackHoldFor(rolledBackAt time.Time, replicasBefore, replicasAfter int32) *types.ScalingRollbackHold {
	dir := ScalingHoldScaleUp
	if replicasAfter < replicasBefore {
		dir = ScalingHoldScaleDown
	}
	return &types.ScalingRollbackHold{Direction: dir, Until: rolledBackAt.Add(reducingHold),
		Reason: fmt.Sprintf("%s %d -> %d rolled back to %d after a DEGRADED effect; the same direction is held for %s (same length as the report's reducing-action hold)",
			dir, replicasBefore, replicasAfter, replicasBefore, reducingHold)}
}

// rollbackHoldAllows 는 current -> target 스케일이 롤백 보류에 걸리는지와 사유다(호출자가 autoscalersMux 를 잡는다).
// 보류는 Until 까지이며 롤백된 방향만 막는다.
func rollbackHoldAllows(job *AutoscalingJob, now time.Time, current, target int32) (bool, string) {
	if job == nil || job.Details == nil || job.Details.RollbackHold == nil {
		return true, ""
	}
	h := job.Details.RollbackHold
	if !now.Before(h.Until) {
		return true, ""
	}
	if (h.Direction == ScalingHoldScaleUp && target > current) || (h.Direction == ScalingHoldScaleDown && target < current) {
		return false, fmt.Sprintf("rollback hold (%s) for another %s: %s", h.Direction, h.Until.Sub(now).Round(time.Second), h.Reason)
	}
	return true, ""
}

// reduceAllowed 는 scale-down(줄이는 방향 조치)을 지금 해도 되는지와 사유다.
//   - 직전 스케일(LastScaleTime) 뒤 10분이 지나야 한다.
//   - 목표가 있는 자원(CPU·메모리)의 사용률이 AUTOSCALING_RELEASE_UTIL_MAX(기본 60 %) 이하여야 한다.
//     보고서는 "예측 사용률"이다: AUTOSCALING_RELEASE_USE_PREDICTION=true 이고 예측 입력이 있으면 예측을 쓰고,
//     없으면 실측으로 판단하며 그 사실을 사유에 남긴다(예측 입력 연결 전까지는 늘 실측).
func reduceAllowed(job *AutoscalingJob, now time.Time, cpuUtil, memUtil int32, getenv func(string) string) (bool, string) {
	if job == nil || job.Request == nil {
		return false, "no autoscaler request"
	}
	if d := job.Details; d != nil && d.LastScaleTime != nil {
		if since := now.Sub(*d.LastScaleTime); since < reducingHold {
			return false, fmt.Sprintf("last scale %s ago < minimum hold %s (report oscillation rule)", since.Round(time.Second), reducingHold)
		}
	}
	max := int32(defaultReleaseUtilMax)
	if v, err := strconv.Atoi(strings.TrimSpace(getenv("AUTOSCALING_RELEASE_UTIL_MAX"))); err == nil && v > 0 && v <= 100 {
		max = int32(v)
	}
	basis := "measured"
	if strings.EqualFold(strings.TrimSpace(getenv("AUTOSCALING_RELEASE_USE_PREDICTION")), "true") {
		basis = "measured (prediction unavailable: no forecast input wired for workloads)"
	}
	var parts []string
	check := func(name string, target, util int32) bool {
		if target <= 0 {
			return true
		}
		parts = append(parts, fmt.Sprintf("%s %d%%", name, util))
		return util <= max
	}
	if !check("cpu", job.Request.TargetCPU, cpuUtil) || !check("memory", job.Request.TargetMemory, memUtil) {
		return false, fmt.Sprintf("utilization %s above the release threshold %d%% (%s)", strings.Join(parts, ", "), max, basis)
	}
	return true, fmt.Sprintf("held >= %s and utilization %s <= %d%% (%s)", reducingHold, strings.Join(parts, ", "), max, basis)
}
