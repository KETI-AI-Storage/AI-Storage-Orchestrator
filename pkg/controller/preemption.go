package controller

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
)

// PreemptionController manages pod preemption operations
type PreemptionController struct {
	k8sClient K8sClientInterface
	jobs      map[string]*PreemptionJob
	jobsMux   sync.RWMutex
	metrics   *types.PreemptionMetrics
	// v2.13 item 7: 효과 판정기(nil 이면 판정·실측 해제량 불가 — UNKNOWN/unavailable + 사유로 기록).
	effectJudge PreemptionEffectJudge
	// v2.13 bundle 1: 회수 전 체크포인트 저장 시간(PREEMPTION_CHECKPOINT_GRACE_ENABLED, 기본 꺼짐).
	checkpointGrace PreemptionCheckpointGrace
}

// PreemptionEffectInput 은 선점 효과 판정 입력이다(Evicted = 퇴거 성공 파드만).
type PreemptionEffectInput struct {
	BeneficiaryNamespace, BeneficiaryName string
	NodeName                              string
	Evicted                               []types.PreemptedPodInfo
	Before                                types.OperatorEffectSample
	ActedAt                               time.Time
}

// PreemptionEffectJudge 는 선점 효과를 실측으로 판정한다(operatorfacade.PreemptionEffect).
type PreemptionEffectJudge interface {
	// CaptureBeneficiary 는 퇴거 직전 수혜 파드 스케줄 여부(0/1)와 trace id(없으면 "-")다.
	CaptureBeneficiary(ctx context.Context, namespace, name string) (types.OperatorEffectSample, string)
	// JudgePreemption 은 퇴거 뒤 판정 구간을 기다려 효과와 대상 노드 실측 해제량을 돌려준다(블로킹).
	JudgePreemption(ctx context.Context, in PreemptionEffectInput) (types.OperatorEffectV1, types.MeasuredFreedRequests)
}

// SetPreemptionEffectJudge 는 효과 판정기를 연결한다.
func (pc *PreemptionController) SetPreemptionEffectJudge(j PreemptionEffectJudge) {
	pc.jobsMux.Lock()
	pc.effectJudge = j
	pc.jobsMux.Unlock()
}

// PreemptionJob represents an active preemption job
type PreemptionJob struct {
	ID        string
	Request   *types.PreemptionRequest
	Status    types.PreemptionStatus
	Details   *types.PreemptionDetails
	CreatedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
}

// NewPreemptionController creates a new preemption controller
func NewPreemptionController(k8sClient K8sClientInterface) *PreemptionController {
	return &PreemptionController{
		k8sClient: k8sClient,
		jobs:      make(map[string]*PreemptionJob),
		metrics: &types.PreemptionMetrics{
			TotalPreemptionJobs:   0,
			ActivePreemptionJobs:  0,
			TotalPodsPreempted:    0,
			SuccessfulPreemptions: 0,
			FailedPreemptions:     0,
			TotalCPUFreed:         "0m",
			TotalMemoryFreed:      "0Mi",
			TotalGPUFreed:         0,
		},
	}
}

// StartPreemption initiates a new preemption operation
func (pc *PreemptionController) StartPreemption(req *types.PreemptionRequest) (*types.PreemptionResponse, error) {
	// Validate request
	if err := pc.validateRequest(req); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}

	// Apply defaults
	pc.applyDefaults(req)

	// Create preemption job
	jobID := fmt.Sprintf("preempt-%s", uuid.New().String()[:8])
	ctx, cancel := context.WithCancel(context.Background())

	job := &PreemptionJob{
		ID:      jobID,
		Request: req,
		Status:  types.PreemptionStatusPending,
		Details: &types.PreemptionDetails{
			CreatedAt:            time.Now(),
			TargetResourceType:   req.ResourceType,
			TargetResourceAmount: req.TargetAmount,
			PreemptionCandidates: make([]types.PreemptionCandidate, 0),
			PreemptedPods:        make([]types.PreemptedPodInfo, 0),
			RequestsReleased:     types.ResourceAmount{},
			EffectState:          types.EffectStateNoneRecorded,
		},
		CreatedAt: time.Now(),
		ctx:       ctx,
		cancel:    cancel,
	}

	// Store job
	pc.jobsMux.Lock()
	pc.jobs[jobID] = job
	pc.metrics.TotalPreemptionJobs++
	pc.metrics.ActivePreemptionJobs++
	// 응답은 goroutine 시작 전에 복사한다(runPreemption 이 job 을 바꾼다).
	status, details := job.Status, clonePreemptionDetails(job.Details)
	pc.jobsMux.Unlock()

	log.Printf("Preemption job %s started: node=%s, resource=%s, target=%s, strategy=%s",
		jobID, req.NodeName, req.ResourceType, req.TargetAmount, req.Strategy)

	// Start preemption goroutine
	go pc.runPreemption(job)

	return &types.PreemptionResponse{
		PreemptionID: jobID,
		Status:       status,
		Message:      "Preemption job started",
		Details:      details,
	}, nil
}

// validateRequest validates the preemption request
func (pc *PreemptionController) validateRequest(req *types.PreemptionRequest) error {
	if req.NodeName == "" {
		return fmt.Errorf("node_name is required")
	}

	if req.ResourceType == "" {
		return fmt.Errorf("resource_type is required")
	}

	validResourceTypes := []string{"cpu", "memory", "gpu", "storage", "storage_iops", "all"}
	isValidResource := false
	for _, rt := range validResourceTypes {
		if req.ResourceType == rt {
			isValidResource = true
			break
		}
	}
	if !isValidResource {
		return fmt.Errorf("invalid resource_type: %s (valid: cpu, memory, gpu, storage, all)", req.ResourceType)
	}

	if req.TargetAmount == "" {
		return fmt.Errorf("target_amount is required")
	}
	if (req.BeneficiaryPod == "") != (req.BeneficiaryNamespace == "") {
		return fmt.Errorf("beneficiary_pod and beneficiary_namespace must be set together")
	}

	// Validate strategy if provided
	if req.Strategy != "" {
		validStrategies := []string{
			string(types.StrategyLowestPriority),
			string(types.StrategyYoungest),
			string(types.StrategyLargestResource),
			string(types.StrategyWeightedScore),
			string(types.StrategyStorageIOHeaviest),
			string(types.StrategyStorageAwareWeighted),
		}
		isValidStrategy := false
		for _, s := range validStrategies {
			if req.Strategy == s {
				isValidStrategy = true
				break
			}
		}
		if !isValidStrategy {
			return fmt.Errorf("invalid strategy: %s", req.Strategy)
		}
	}

	return nil
}

// applyDefaults applies default values to the request
func (pc *PreemptionController) applyDefaults(req *types.PreemptionRequest) {
	if req.Strategy == "" {
		req.Strategy = string(types.StrategyLowestPriority)
	}
	if req.MaxPodsToPreempt == 0 {
		req.MaxPodsToPreempt = 10
	}
	if req.GracePeriodSeconds == 0 {
		req.GracePeriodSeconds = 30
	}
	if req.ProtectedNamespaces == nil {
		req.ProtectedNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}
	}
}

// runPreemption executes the preemption workflow
func (pc *PreemptionController) runPreemption(job *PreemptionJob) {
	defer func() {
		pc.jobsMux.Lock()
		pc.metrics.ActivePreemptionJobs--
		now := time.Now()
		pc.metrics.LastPreemptionTime = &now
		pc.jobsMux.Unlock()
	}()

	// Phase 1: Analyze node state
	pc.updateJobStatus(job, types.PreemptionStatusAnalyzing)

	// v2.13 item 7: 수혜 파드가 있으면 그 priority 보다 낮은 파드만 후보가 되게 MinPriority 를 제한하고,
	// 퇴거 직전 수혜 파드 상태(Pending 인지)를 실측한다. 이미 스케줄돼 있으면 아무것도 퇴거하지 않는다.
	before, trace := types.OperatorEffectSample{UnavailableReason: "no beneficiary pod in the request"}, "-"
	if job.Request.BeneficiaryPod != "" {
		var stop bool
		if before, trace, stop = pc.resolveBeneficiary(job); stop {
			return
		}
	}

	nodeState, err := pc.analyzeNodeState(job)
	if err != nil {
		pc.failJob(job, fmt.Sprintf("failed to analyze node state: %v", err))
		return
	}

	pc.jobsMux.Lock()
	job.Details.InitialNodeState = *nodeState
	pc.jobsMux.Unlock()

	// Phase 2: Find preemption candidates
	candidates, err := pc.findPreemptionCandidates(job, nodeState)
	if err != nil {
		pc.failJob(job, fmt.Sprintf("failed to find preemption candidates: %v", err))
		return
	}

	pc.jobsMux.Lock()
	job.Details.PreemptionCandidates = candidates
	job.Details.TotalPodsAnalyzed = int32(len(candidates))
	pc.jobsMux.Unlock()

	// Phase 3: Select pods to preempt based on strategy
	selectedPods := pc.selectPodsToPreempt(job, candidates)

	if len(selectedPods) == 0 {
		log.Printf("Preemption job %s: No suitable candidates found for preemption", job.ID)
		pc.completeWithoutEviction(job, trace, fmt.Sprintf("no running pod on %s with priority < %d outside protected namespaces%s; nothing evicted",
			job.Request.NodeName, job.Request.MinPriority, nsScope(job.Request.Namespace)))
		return
	}

	pc.jobsMux.Lock()
	job.Details.PodsToPreempt = int32(len(selectedPods))
	pc.jobsMux.Unlock()

	// Phase 4: Execute preemption
	pc.updateJobStatus(job, types.PreemptionStatusExecuting)

	if err := pc.executePreemption(job, selectedPods); err != nil {
		pc.failJob(job, fmt.Sprintf("failed to execute preemption: %v", err))
		return
	}

	// Phase 5: Complete job — 목표 달성은 실측 해제량으로 효과 판정 때 정한다.
	pc.jobsMux.Lock()
	job.Status = types.PreemptionStatusCompleted
	completedAt := time.Now()
	job.Details.CompletedAt = &completedAt
	job.Details.TargetAchieved = false
	job.Details.TargetBasis = "pending: measured freed requests are read when the effect is judged"
	evicted := make([]types.PreemptedPodInfo, 0, len(job.Details.PreemptedPods))
	for _, p := range job.Details.PreemptedPods {
		if p.Status == "success" {
			evicted = append(evicted, p)
		}
	}
	job.Details.EffectState = types.EffectStatePending
	judge := pc.effectJudge
	pc.jobsMux.Unlock()

	log.Printf("Preemption job %s completed: %d pods preempted; effect judgement pending", job.ID, job.Details.SuccessfulPreemptions)
	pc.judgePreemptionEffect(job, judge, PreemptionEffectInput{BeneficiaryNamespace: job.Request.BeneficiaryNamespace,
		BeneficiaryName: job.Request.BeneficiaryPod, NodeName: job.Request.NodeName, Evicted: evicted, Before: before,
		ActedAt: firstEvictionTime(evicted, completedAt)}, trace)
}

func nsScope(ns string) string {
	if ns == "" {
		return ""
	}
	return " in namespace " + ns
}

func firstEvictionTime(evicted []types.PreemptedPodInfo, fallback time.Time) time.Time {
	t := fallback
	for _, e := range evicted {
		if e.PreemptedAt.Before(t) {
			t = e.PreemptedAt
		}
	}
	return t
}

// resolveBeneficiary 는 수혜 파드 priority 로 MinPriority 를 제한하고 퇴거 직전 상태를 잰다. stop=true 면 작업이 끝났다.
func (pc *PreemptionController) resolveBeneficiary(job *PreemptionJob) (types.OperatorEffectSample, string, bool) {
	ns, name := job.Request.BeneficiaryNamespace, job.Request.BeneficiaryPod
	info, err := pc.k8sClient.GetPodResourceInfo(context.Background(), ns, name)
	if err != nil || info == nil {
		pc.failJob(job, fmt.Sprintf("beneficiary pod %s/%s cannot be read (no eviction): %v", ns, name, err))
		return types.OperatorEffectSample{}, "-", true
	}
	prio := info.PriorityValue
	pc.jobsMux.Lock()
	if job.Request.MinPriority == 0 || job.Request.MinPriority > prio {
		job.Request.MinPriority = prio
	}
	job.Details.Beneficiary = ns + "/" + name
	job.Details.BeneficiaryPriority = &prio
	judge := pc.effectJudge
	pc.jobsMux.Unlock()
	before, trace := types.OperatorEffectSample{UnavailableReason: "preemption effect judge (pod reader) is not configured"}, "-"
	if judge != nil {
		ctx, cancel := context.WithTimeout(job.ctx, 30*time.Second)
		before, trace = judge.CaptureBeneficiary(ctx, ns, name)
		cancel()
	}
	if before.OK() && *before.Value >= 1 {
		pc.completeWithoutEviction(job, trace, fmt.Sprintf("beneficiary %s/%s is already scheduled; nothing evicted", ns, name))
		return before, trace, true
	}
	return before, trace, false
}

// completeWithoutEviction 은 퇴거 없이 끝난 작업을 기록한다(effect_state=none_recorded, [P6] 줄은 UNKNOWN + 사유).
func (pc *PreemptionController) completeWithoutEviction(job *PreemptionJob, trace, reason string) {
	pc.jobsMux.Lock()
	job.Status = types.PreemptionStatusCompleted
	job.Details.PodsToPreempt = 0
	completedAt := time.Now()
	job.Details.CompletedAt = &completedAt
	job.Details.EffectState = types.EffectStateNoneRecorded
	job.Details.TargetAchieved = false
	job.Details.TargetBasis = "unavailable: nothing evicted"
	job.Details.MeasuredFreed = types.MeasuredFreedRequests{Availability: "unavailable", Reason: "nothing evicted"}
	pc.jobsMux.Unlock()
	eff := types.OperatorEffectV1{Operator: "preemption", Effect: types.EffectUnknown, Basis: "beneficiary_scheduled",
		Verification: types.VerificationUnverified, Reason: reason + "; effect not judged"}
	log.Printf("trace_id=%s [P6] %s", orDash(trace), eff.P6Line("no_eviction", pc.p6Extra(job, nil)))
}

func (pc *PreemptionController) p6Extra(job *PreemptionJob, freed *types.MeasuredFreedRequests) string {
	pc.jobsMux.RLock()
	defer pc.jobsMux.RUnlock()
	var ev []string
	for _, p := range job.Details.PreemptedPods {
		if p.Status == "success" {
			ev = append(ev, p.PodNamespace+"/"+p.PodName)
		}
	}
	evs := strings.Join(ev, ",")
	if evs == "" {
		evs = "-"
	}
	ben := job.Details.Beneficiary
	if ben == "" {
		ben = "-"
	}
	extra := fmt.Sprintf("beneficiary=%s node=%s evicted=%s evicted_count=%d", ben, job.Request.NodeName, evs, len(ev))
	if g := job.Details.CheckpointGraceSeconds; g != nil {
		extra += fmt.Sprintf(" checkpoint_grace_s=%d", *g)
	}
	if r := resumeText(job.Details.PreemptedPods); r != "" {
		extra += " resume=" + r
	}
	if freed != nil {
		if freed.Availability == "available" {
			extra += fmt.Sprintf(" freed_cpu_m=%d freed_memory_bytes=%d freed_gpu=%d", freed.CPUMilli, freed.MemoryBytes, freed.GPU)
		} else {
			extra += " freed=unavailable"
		}
		extra += fmt.Sprintf(" target_achieved=%v", job.Details.TargetAchieved)
	}
	return extra + " preemption=" + job.ID
}

// judgePreemptionEffect 는 퇴거 뒤 효과를 판정해 GET 상태에 노출하고 [P6] preemption 줄을 남긴다.
func (pc *PreemptionController) judgePreemptionEffect(job *PreemptionJob, judge PreemptionEffectJudge, in PreemptionEffectInput, trace string) {
	var eff types.OperatorEffectV1
	var freed types.MeasuredFreedRequests
	if judge == nil {
		now := time.Now()
		b := in.Before
		eff = types.OperatorEffectV1{Operator: "preemption", Effect: types.EffectUnknown, Basis: "beneficiary_scheduled", Before: &b,
			Verification: types.VerificationUnverified, Reason: "preemption effect judge (pod reader) is not configured", ActedAt: &in.ActedAt, JudgedAt: &now}
		freed = types.MeasuredFreedRequests{Availability: "unavailable", Reason: "preemption effect judge (pod reader) is not configured"}
	} else {
		eff, freed = judge.JudgePreemption(job.ctx, in)
	}
	if eff.TraceID == "" || eff.TraceID == "-" {
		eff.TraceID = orDash(trace)
	}
	pc.jobsMux.Lock()
	job.Details.MeasuredFreed = freed
	job.Details.TargetAchieved, job.Details.TargetBasis = pc.checkTargetAchieved(job.Request, freed)
	job.Details.Effect = &eff
	job.Details.EffectState = types.EffectStateJudged
	now := time.Now()
	job.Details.UpdatedAt = &now
	pc.jobsMux.Unlock()
	log.Printf("trace_id=%s [P6] %s", eff.TraceID, eff.P6Line("evicted", pc.p6Extra(job, &freed)))
}

// analyzeNodeState analyzes the current resource state of the node
func (pc *PreemptionController) analyzeNodeState(job *PreemptionJob) (*types.NodeResourceState, error) {
	ctx := context.Background()
	nodeName := job.Request.NodeName

	// Get node metrics
	cpuPercent, memoryPercent, err := pc.k8sClient.GetNodeMetrics(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node metrics: %w", err)
	}

	// Get node capacity
	cpuCapacity, memoryCapacity, gpuCapacity, err := pc.k8sClient.GetNodeCapacity(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node capacity: %w", err)
	}

	// Get pod count
	podCount, err := pc.k8sClient.GetNodePodCount(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod count: %w", err)
	}

	// Get GPU utilization
	gpuPercent := int32(0)
	if gpuCapacity > 0 {
		gpuUtil, err := pc.k8sClient.GetNodeGPUUtilization(ctx, nodeName)
		if err == nil {
			gpuPercent = gpuUtil
		}
	}

	return &types.NodeResourceState{
		NodeName:          nodeName,
		CPUAllocatable:    cpuCapacity,
		MemoryAllocatable: memoryCapacity,
		GPUAllocatable:    gpuCapacity,
		CPUPercent:        cpuPercent,
		MemoryPercent:     memoryPercent,
		GPUPercent:        gpuPercent,
		PodCount:          podCount,
	}, nil
}

// findPreemptionCandidates finds pods that can be preempted
func (pc *PreemptionController) findPreemptionCandidates(job *PreemptionJob, nodeState *types.NodeResourceState) ([]types.PreemptionCandidate, error) {
	ctx := context.Background()
	candidates := make([]types.PreemptionCandidate, 0)

	// Get all pods on the node
	pods, err := pc.k8sClient.ListPodsOnNode(ctx, job.Request.NodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to list pods on node: %w", err)
	}

	// Get pod details
	for _, pod := range pods {
		// Use pod namespace and name directly from PodRef
		podNamespace := pod.Namespace
		podName := pod.Name

		// Skip protected namespaces
		if pc.isProtectedNamespace(podNamespace, job.Request.ProtectedNamespaces) {
			continue
		}

		// Filter by requested namespace
		if job.Request.Namespace != "" && podNamespace != job.Request.Namespace {
			continue
		}

		// Get pod priority and resource info
		podInfo, err := pc.k8sClient.GetPodResourceInfo(ctx, podNamespace, podName)
		if err != nil {
			log.Printf("Warning: Failed to get pod info for %s/%s: %v", podNamespace, podName, err)
			continue
		}

		// Skip pods with priority >= MinPriority
		if podInfo.PriorityValue >= job.Request.MinPriority {
			continue
		}

		// Calculate age
		age := time.Since(podInfo.CreationTime)
		ageStr := formatDuration(age)

		// Calculate preemption score based on strategy
		score := pc.calculatePreemptionScore(job.Request.Strategy, podInfo)

		candidate := types.PreemptionCandidate{
			PodName:       podName,
			PodNamespace:  podNamespace,
			PriorityClass: podInfo.PriorityClass,
			PriorityValue: podInfo.PriorityValue,
			ResourceRequests: types.ResourceAmount{
				CPU:              formatMillicores(podInfo.CPURequest),
				Memory:           formatBytes(podInfo.MemoryRequest),
				GPU:              podInfo.GPURequest,
				StorageReadMBps:  podInfo.StorageReadMBps,
				StorageWriteMBps: podInfo.StorageWriteMBps,
				StorageIOPS:      podInfo.StorageIOPS,
			},
			CreationTime:     podInfo.CreationTime,
			Age:              ageStr,
			PreemptionScore:  score,
			PreemptionReason: pc.generatePreemptionReason(job.Request.Strategy, podInfo, job.Request.MinPriority),
			Selected:         false,
			UID:              podInfo.UID,
			OwnerKind:        podInfo.OwnerKind,
			OwnerUID:         podInfo.OwnerUID,
			OwnerName:        podInfo.OwnerName,
		}

		candidates = append(candidates, candidate)
	}

	sortPreemptionCandidates(job.Request, candidates)
	return candidates, nil
}

// sortPreemptionCandidates 는 preemption score 오름차순(먼저 퇴거)으로 정렬한다. 같은 점수면 요청 자원(resource_type)이
// 큰 파드가 먼저(퇴거 파드 수 최소화), 그다음 namespace/name 순(결정적 — 정책 엔진이 같은 순서로 노드를 고른다).
func sortPreemptionCandidates(req *types.PreemptionRequest, c []types.PreemptionCandidate) {
	size := func(x types.PreemptionCandidate) int64 {
		switch req.ResourceType {
		case "cpu":
			return parseCPUQuantity(x.ResourceRequests.CPU)
		case "memory":
			return parseMemoryQuantity(x.ResourceRequests.Memory)
		case "gpu":
			return int64(x.ResourceRequests.GPU)
		}
		return 0
	}
	sort.SliceStable(c, func(i, j int) bool {
		if c[i].PreemptionScore != c[j].PreemptionScore {
			return c[i].PreemptionScore < c[j].PreemptionScore
		}
		if si, sj := size(c[i]), size(c[j]); si != sj {
			return si > sj
		}
		return c[i].PodNamespace+"/"+c[i].PodName < c[j].PodNamespace+"/"+c[j].PodName
	})
}

func parseCPUQuantity(s string) int64    { return (&PreemptionController{}).parseCPU(s) }
func parseMemoryQuantity(s string) int64 { return (&PreemptionController{}).parseMemory(s) }

// generatePreemptionReason generates a human-readable reason for preemption based on strategy
func (pc *PreemptionController) generatePreemptionReason(strategy string, podInfo *types.PodResourceInfo, minPriority int32) string {
	switch types.PreemptionStrategy(strategy) {
	case types.StrategyLowestPriority:
		return fmt.Sprintf("Priority %d < MinPriority %d", podInfo.PriorityValue, minPriority)

	case types.StrategyYoungest:
		age := time.Since(podInfo.CreationTime)
		return fmt.Sprintf("Young pod (age: %s), Priority %d < %d", formatDuration(age), podInfo.PriorityValue, minPriority)

	case types.StrategyLargestResource:
		return fmt.Sprintf("Large resource consumer (CPU: %s, Mem: %s), Priority %d < %d",
			formatMillicores(podInfo.CPURequest), formatBytes(podInfo.MemoryRequest),
			podInfo.PriorityValue, minPriority)

	case types.StrategyWeightedScore:
		return fmt.Sprintf("Weighted score selection, Priority %d < %d", podInfo.PriorityValue, minPriority)

	case types.StrategyStorageIOHeaviest:
		return fmt.Sprintf("High storage I/O (Read: %dMB/s, Write: %dMB/s, IOPS: %d), Priority %d < %d",
			podInfo.StorageReadMBps, podInfo.StorageWriteMBps, podInfo.StorageIOPS,
			podInfo.PriorityValue, minPriority)

	case types.StrategyStorageAwareWeighted:
		return fmt.Sprintf("Storage-aware weighted (I/O: %dMB/s, CPU: %s, GPU: %d), Priority %d < %d",
			podInfo.StorageReadMBps+podInfo.StorageWriteMBps,
			formatMillicores(podInfo.CPURequest), podInfo.GPURequest,
			podInfo.PriorityValue, minPriority)

	default:
		return fmt.Sprintf("Priority %d < MinPriority %d", podInfo.PriorityValue, minPriority)
	}
}

// calculatePreemptionScore calculates a score for pod preemption (lower = preempt first)
func (pc *PreemptionController) calculatePreemptionScore(strategy string, podInfo *types.PodResourceInfo) float64 {
	switch types.PreemptionStrategy(strategy) {
	case types.StrategyLowestPriority:
		// Lower priority = lower score = preempt first
		return float64(podInfo.PriorityValue)

	case types.StrategyYoungest:
		// Younger pods = lower score = preempt first
		age := time.Since(podInfo.CreationTime)
		return age.Seconds()

	case types.StrategyLargestResource:
		// Larger resource = lower score = preempt first (negate to reverse)
		totalResource := float64(podInfo.CPURequest) + float64(podInfo.MemoryRequest)/1e9
		return -totalResource

	case types.StrategyWeightedScore:
		// Combined score: priority (40%), age (30%), resource (30%)
		priorityScore := float64(podInfo.PriorityValue) / 1000.0    // normalize
		ageScore := time.Since(podInfo.CreationTime).Hours() / 24.0 // normalize to days
		resourceScore := (float64(podInfo.CPURequest)/1000.0 + float64(podInfo.MemoryRequest)/1e9) / 10.0

		// Lower combined score = preempt first
		return 0.4*priorityScore + 0.3*(-ageScore) + 0.3*(-resourceScore)

	case types.StrategyStorageIOHeaviest:
		// Higher storage I/O = lower score = preempt first
		// This is useful when storage bandwidth is the bottleneck
		// Total I/O throughput in MB/s (read + write) + IOPS normalized
		totalThroughput := float64(podInfo.StorageReadMBps + podInfo.StorageWriteMBps)
		iopsNormalized := float64(podInfo.StorageIOPS) / 100.0 // normalize IOPS (divide by 100)

		// Negate to make higher I/O = lower score = preempt first
		return -(totalThroughput + iopsNormalized)

	case types.StrategyStorageAwareWeighted:
		// Combined score including storage I/O:
		// Priority (30%), Age (20%), Compute resources (25%), Storage I/O (25%)
		//
		// This strategy is designed for AI/ML workloads where both compute
		// and storage I/O are important factors for preemption decisions

		// Priority score (lower priority = lower score)
		priorityScore := float64(podInfo.PriorityValue) / 1000.0

		// Age score (younger = lower score, minimize work loss)
		ageScore := time.Since(podInfo.CreationTime).Hours() / 24.0

		// Compute resource score (larger = lower score)
		cpuNorm := float64(podInfo.CPURequest) / 4000.0 // normalize: 4 cores = 1.0
		memNorm := float64(podInfo.MemoryRequest) / 8e9 // normalize: 8GB = 1.0
		gpuNorm := float64(podInfo.GPURequest) / 2.0    // normalize: 2 GPUs = 1.0
		computeScore := cpuNorm + memNorm + gpuNorm*2.0 // GPU weighted more

		// Storage I/O score (higher I/O = lower score)
		readNorm := float64(podInfo.StorageReadMBps) / 500.0   // normalize: 500 MB/s = 1.0
		writeNorm := float64(podInfo.StorageWriteMBps) / 200.0 // normalize: 200 MB/s = 1.0
		iopsNorm := float64(podInfo.StorageIOPS) / 5000.0      // normalize: 5000 IOPS = 1.0
		storageScore := readNorm + writeNorm + iopsNorm

		// Combined weighted score (lower = preempt first)
		return 0.30*priorityScore + 0.20*(-ageScore) + 0.25*(-computeScore) + 0.25*(-storageScore)

	default:
		return float64(podInfo.PriorityValue)
	}
}

// selectPodsToPreempt selects which pods to preempt to meet the target
func (pc *PreemptionController) selectPodsToPreempt(job *PreemptionJob, candidates []types.PreemptionCandidate) []types.PreemptionCandidate {
	selectedPods := make([]types.PreemptionCandidate, 0)
	targetAmount := pc.parseResourceAmount(job.Request.TargetAmount, job.Request.ResourceType)
	accumulatedAmount := int64(0)

	for i := range candidates {
		if len(selectedPods) >= int(job.Request.MaxPodsToPreempt) {
			break
		}

		if accumulatedAmount >= targetAmount {
			break
		}

		candidate := &candidates[i]
		candidate.Selected = true

		// Accumulate resource based on type
		switch job.Request.ResourceType {
		case "cpu":
			accumulatedAmount += pc.parseCPU(candidate.ResourceRequests.CPU)
		case "memory":
			accumulatedAmount += pc.parseMemory(candidate.ResourceRequests.Memory)
		case "gpu":
			accumulatedAmount += int64(candidate.ResourceRequests.GPU)
		case "storage":
			// For storage, accumulate total I/O throughput (read + write MB/s)
			accumulatedAmount += candidate.ResourceRequests.StorageReadMBps + candidate.ResourceRequests.StorageWriteMBps
		case "storage_iops":
			// For storage IOPS specifically
			accumulatedAmount += candidate.ResourceRequests.StorageIOPS
		case "all":
			// For "all", we just count pods
			accumulatedAmount++
		}

		selectedPods = append(selectedPods, *candidate)
	}

	return selectedPods
}

// executePreemption executes the actual pod eviction.
// 해제량은 퇴거 성공 파드의 요청량(cpu·memory·gpu)만 합산해 requests_released 로 보고한다.
// 스토리지 처리량은 요청량이 아니므로 해제량에 넣지 않는다. 선택한 퇴거가 모두 실패하면 오류.
func (pc *PreemptionController) executePreemption(job *PreemptionJob, selectedPods []types.PreemptionCandidate) error {
	ctx := context.Background()
	results := make([]types.PreemptedPodInfo, 0)

	totalCPU := int64(0)
	totalMemory := int64(0)
	totalGPU := int32(0)
	succeeded := 0

	pc.jobsMux.Lock()
	benPrio := job.Details.BeneficiaryPriority
	grace, cg := job.Request.GracePeriodSeconds, pc.checkpointGrace
	if cg.Enabled {
		grace = cg.Seconds
		s := cg.Seconds
		job.Details.CheckpointGraceSeconds = &s
		job.Details.CheckpointGraceNote = checkpointGraceNote(s)
	}
	pc.jobsMux.Unlock()
	pdb := pdbBudget{}
	for _, pod := range selectedPods {
		preemptedAt := time.Now()
		result := types.PreemptedPodInfo{
			PodName:       pod.PodName,
			PodNamespace:  pod.PodNamespace,
			PriorityValue: pod.PriorityValue,
			PreemptedAt:   preemptedAt,
			UID:           pod.UID,
			OwnerKind:     pod.OwnerKind,
			OwnerUID:      pod.OwnerUID,
			OwnerName:     pod.OwnerName,
			Resume:        resumePath(pod.OwnerKind, pod.OwnerName),
		}
		// v2.13 item 7: 수혜 파드보다 priority 가 낮지 않은 파드는 절대 퇴거하지 않는다(후보 필터의 이중 확인).
		if benPrio != nil && pod.PriorityValue >= *benPrio {
			result.Status = "skipped"
			result.ErrorMessage = fmt.Sprintf("priority %d is not lower than the beneficiary's %d", pod.PriorityValue, *benPrio)
			results = append(results, result)
			continue
		}

		// v2.13 bundle 1: 서비스형(Deployment/StatefulSet) 파드는 PDB 가 허용하는 중단 수 안에서만 퇴거한다.
		var pdbName string
		if cg.Enabled {
			var why string
			if pdbName, why = pc.pdbAllows(ctx, &pdb, pod); why != "" {
				result.Status = "skipped"
				result.ErrorMessage = why
				results = append(results, result)
				continue
			}
		}

		err := pc.k8sClient.EvictPod(ctx, pod.PodNamespace, pod.PodName, grace)

		if err != nil {
			result.Status = "failed"
			result.ErrorMessage = err.Error()
			log.Printf("Failed to evict pod %s/%s: %v", pod.PodNamespace, pod.PodName, err)

			pc.jobsMux.Lock()
			job.Details.FailedPreemptions++
			pc.metrics.FailedPreemptions++
			pc.jobsMux.Unlock()
		} else {
			pdb.used(pdbName)
			succeeded++
			result.Status = "success"
			result.RequestsReleased = types.ResourceAmount{
				CPU:    pod.ResourceRequests.CPU,
				Memory: pod.ResourceRequests.Memory,
				GPU:    pod.ResourceRequests.GPU,
			}
			log.Printf("Successfully evicted pod %s/%s (requests released: cpu=%s memory=%s gpu=%d)",
				pod.PodNamespace, pod.PodName,
				pod.ResourceRequests.CPU, pod.ResourceRequests.Memory, pod.ResourceRequests.GPU)

			totalCPU += pc.parseCPU(pod.ResourceRequests.CPU)
			totalMemory += pc.parseMemory(pod.ResourceRequests.Memory)
			totalGPU += pod.ResourceRequests.GPU

			pc.jobsMux.Lock()
			job.Details.SuccessfulPreemptions++
			pc.metrics.SuccessfulPreemptions++
			pc.metrics.TotalPodsPreempted++
			pc.jobsMux.Unlock()
		}

		results = append(results, result)
	}

	pc.jobsMux.Lock()
	job.Details.PreemptedPods = results
	job.Details.RequestsReleased = types.ResourceAmount{
		CPU:    formatMillicores(totalCPU),
		Memory: formatBytes(totalMemory),
		GPU:    totalGPU,
	}
	job.Details.MeasuredFreed = types.MeasuredFreedRequests{Availability: "unavailable", Reason: "pending: measured when the effect is judged"}
	pc.updateGlobalMetrics(totalCPU, totalMemory, totalGPU)
	pc.jobsMux.Unlock()

	if len(selectedPods) > 0 && succeeded == 0 {
		return fmt.Errorf("all %d selected evictions failed", len(selectedPods))
	}
	return nil
}

// checkTargetAchieved 는 실측 해제량(퇴거 뒤 대상 노드에서 할당이 풀린 요청량)으로 목표 달성을 판정한다.
// 해제량을 읽지 못했거나 스토리지 처리량·IOPS 목표(측정하지 않음)면 달성으로 판정하지 않는다.
func (pc *PreemptionController) checkTargetAchieved(req *types.PreemptionRequest, freed types.MeasuredFreedRequests) (bool, string) {
	if freed.Availability != "available" {
		return false, "unavailable: " + orUnknownReason(freed.Reason)
	}
	targetAmount := pc.parseResourceAmount(req.TargetAmount, req.ResourceType)
	var got int64
	switch req.ResourceType {
	case "cpu":
		got = freed.CPUMilli
	case "memory":
		got = freed.MemoryBytes
	case "gpu":
		got = int64(freed.GPU)
	case "all":
		got = int64(len(freed.Gone))
	default:
		return false, "unavailable: storage throughput freed by eviction is not measured"
	}
	return got >= targetAmount, "measured_freed_requests"
}

func orUnknownReason(s string) string {
	if s == "" {
		return "reason not reported"
	}
	return s
}

// Helper functions

func (pc *PreemptionController) updateJobStatus(job *PreemptionJob, status types.PreemptionStatus) {
	pc.jobsMux.Lock()
	defer pc.jobsMux.Unlock()

	job.Status = status
	now := time.Now()
	job.Details.UpdatedAt = &now
}

func (pc *PreemptionController) failJob(job *PreemptionJob, errorMsg string) {
	pc.jobsMux.Lock()
	defer pc.jobsMux.Unlock()

	job.Status = types.PreemptionStatusFailed
	job.Details.ErrorMessage = errorMsg
	completedAt := time.Now()
	job.Details.CompletedAt = &completedAt
	log.Printf("Preemption job %s failed: %s", job.ID, errorMsg)
}

func (pc *PreemptionController) parsePodFullName(fullName string) (namespace, name string) {
	parts := strings.SplitN(fullName, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "default", fullName
}

func (pc *PreemptionController) isProtectedNamespace(namespace string, protected []string) bool {
	for _, ns := range protected {
		if namespace == ns {
			return true
		}
	}
	return false
}

func (pc *PreemptionController) parseResourceAmount(amount string, resourceType string) int64 {
	switch resourceType {
	case "cpu":
		return pc.parseCPU(amount)
	case "memory":
		return pc.parseMemory(amount)
	case "gpu":
		val, _ := strconv.ParseInt(amount, 10, 64)
		return val
	case "all":
		val, _ := strconv.ParseInt(amount, 10, 64)
		return val
	default:
		return 0
	}
}

func (pc *PreemptionController) parseCPU(cpuStr string) int64 {
	cpuStr = strings.TrimSpace(cpuStr)
	if cpuStr == "" {
		return 0
	}

	// Handle millicores (e.g., "500m")
	if strings.HasSuffix(cpuStr, "m") {
		val, _ := strconv.ParseInt(strings.TrimSuffix(cpuStr, "m"), 10, 64)
		return val
	}

	// Handle cores (e.g., "2")
	val, _ := strconv.ParseFloat(cpuStr, 64)
	return int64(val * 1000)
}

func (pc *PreemptionController) parseMemory(memStr string) int64 {
	memStr = strings.TrimSpace(memStr)
	if memStr == "" {
		return 0
	}

	// Regular expression to parse memory values
	re := regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([KMGTPE]i?)?[Bb]?$`)
	matches := re.FindStringSubmatch(memStr)

	if len(matches) < 2 {
		val, _ := strconv.ParseInt(memStr, 10, 64)
		return val
	}

	val, _ := strconv.ParseFloat(matches[1], 64)
	unit := ""
	if len(matches) >= 3 {
		unit = matches[2]
	}

	multipliers := map[string]float64{
		"":   1,
		"K":  1000,
		"Ki": 1024,
		"M":  1000 * 1000,
		"Mi": 1024 * 1024,
		"G":  1000 * 1000 * 1000,
		"Gi": 1024 * 1024 * 1024,
		"T":  1000 * 1000 * 1000 * 1000,
		"Ti": 1024 * 1024 * 1024 * 1024,
		"P":  1000 * 1000 * 1000 * 1000 * 1000,
		"Pi": 1024 * 1024 * 1024 * 1024 * 1024,
	}

	multiplier := multipliers[unit]
	return int64(val * multiplier)
}

func (pc *PreemptionController) updateGlobalMetrics(cpuFreed, memoryFreed int64, gpuFreed int32) {
	// Update cumulative metrics
	existingCPU := pc.parseCPU(pc.metrics.TotalCPUFreed)
	existingMemory := pc.parseMemory(pc.metrics.TotalMemoryFreed)

	pc.metrics.TotalCPUFreed = formatMillicores(existingCPU + cpuFreed)
	pc.metrics.TotalMemoryFreed = formatBytes(existingMemory + memoryFreed)
	pc.metrics.TotalGPUFreed += gpuFreed
}

// clonePreemptionDetails returns a deep copy of d so callers outside the lock
// cannot race with executePreemption which appends to PreemptedPods and mutates
// counter fields under jobsMux.Lock.
func clonePreemptionDetails(d *types.PreemptionDetails) *types.PreemptionDetails {
	if d == nil {
		return nil
	}
	c := *d // shallow copy — scalars, value-type structs (InitialNodeState, RequestsReleased)
	if d.UpdatedAt != nil {
		t := *d.UpdatedAt
		c.UpdatedAt = &t
	}
	if d.CompletedAt != nil {
		t := *d.CompletedAt
		c.CompletedAt = &t
	}
	// PreemptionCandidates: populated during analysis; elements are value types.
	if d.PreemptionCandidates != nil {
		c.PreemptionCandidates = make([]types.PreemptionCandidate, len(d.PreemptionCandidates))
		copy(c.PreemptionCandidates, d.PreemptionCandidates)
	}
	// PreemptedPods: appended to during execution.
	if d.PreemptedPods != nil {
		c.PreemptedPods = make([]types.PreemptedPodInfo, len(d.PreemptedPods))
		copy(c.PreemptedPods, d.PreemptedPods)
	}
	if d.BeneficiaryPriority != nil {
		v := *d.BeneficiaryPriority
		c.BeneficiaryPriority = &v
	}
	c.MeasuredFreed.Gone = append([]string(nil), d.MeasuredFreed.Gone...)
	c.MeasuredFreed.StillAllocated = append([]string(nil), d.MeasuredFreed.StillAllocated...)
	c.Effect = d.Effect.Clone()
	return &c
}

// GetPreemption retrieves a preemption job by ID
func (pc *PreemptionController) GetPreemption(jobID string) (*types.PreemptionResponse, error) {
	pc.jobsMux.RLock()
	job, exists := pc.jobs[jobID]
	var details *types.PreemptionDetails
	var status types.PreemptionStatus
	var id string
	if exists {
		details = clonePreemptionDetails(job.Details)
		status = job.Status
		id = job.ID
	}
	pc.jobsMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("preemption job not found: %s", jobID)
	}

	return &types.PreemptionResponse{
		PreemptionID: id,
		Status:       status,
		Message:      pc.getStatusMessage(status),
		Details:      details,
	}, nil
}

// ListPreemptions lists all preemption jobs
func (pc *PreemptionController) ListPreemptions() []*types.PreemptionResponse {
	pc.jobsMux.RLock()
	defer pc.jobsMux.RUnlock()

	result := make([]*types.PreemptionResponse, 0, len(pc.jobs))
	for _, job := range pc.jobs {
		result = append(result, &types.PreemptionResponse{
			PreemptionID: job.ID,
			Status:       job.Status,
			Message:      pc.getStatusMessage(job.Status),
			Details:      clonePreemptionDetails(job.Details),
		})
	}
	return result
}

// GetMetrics returns preemption metrics
func (pc *PreemptionController) GetMetrics() *types.PreemptionMetrics {
	pc.jobsMux.RLock()
	defer pc.jobsMux.RUnlock()

	metrics := *pc.metrics
	return &metrics
}

// getStatusMessage returns a human-readable status message
func (pc *PreemptionController) getStatusMessage(status types.PreemptionStatus) string {
	switch status {
	case types.PreemptionStatusPending:
		return "Preemption job is pending"
	case types.PreemptionStatusAnalyzing:
		return "Analyzing node and pod state"
	case types.PreemptionStatusExecuting:
		return "Executing pod evictions"
	case types.PreemptionStatusCompleted:
		return "Preemption completed"
	case types.PreemptionStatusFailed:
		return "Preemption failed"
	default:
		return "Unknown status"
	}
}

// Helper functions for formatting
func formatMillicores(millicores int64) string {
	if millicores >= 1000 && millicores%1000 == 0 {
		return fmt.Sprintf("%d", millicores/1000)
	}
	return fmt.Sprintf("%dm", millicores)
}

func formatBytes(bytes int64) string {
	const (
		Ki = 1024
		Mi = Ki * 1024
		Gi = Mi * 1024
		Ti = Gi * 1024
	)

	switch {
	case bytes >= Ti:
		return fmt.Sprintf("%dTi", bytes/Ti)
	case bytes >= Gi:
		return fmt.Sprintf("%dGi", bytes/Gi)
	case bytes >= Mi:
		return fmt.Sprintf("%dMi", bytes/Mi)
	case bytes >= Ki:
		return fmt.Sprintf("%dKi", bytes/Ki)
	default:
		return fmt.Sprintf("%d", bytes)
	}
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
