package controller

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
)

// LoadbalancingController manages loadbalancing operations
type LoadbalancingController struct {
	k8sClient           K8sClientInterface
	migrationController *MigrationController
	jobs                map[string]*LoadbalancingJob
	jobsMux             sync.RWMutex
	metrics             *types.LoadbalancingMetrics
	// v2.13 item 7: closed loop 이동 실행기·효과 판정기(loadbalancing_closed_loop.go), 설정 기본값.
	moves       LoadbalanceMoveExecutor
	effectJudge LoadbalanceEffectJudge
	defaults    LoadbalanceDefaults
	// v2.13 bundle 1: DEGRADED 판정 뒤 옮긴 파드를 출발 노드로 되돌리는지(LOADBALANCE_ROLLBACK_ENABLED, 기본 꺼짐).
	rollbackEnabled bool
}

// LoadbalancingJob represents an active loadbalancing job
type LoadbalancingJob struct {
	ID        string
	Request   *types.LoadbalancingRequest
	Status    types.LoadbalancingStatus
	Details   *types.LoadbalancingDetails
	CreatedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	cycle     int
}

// NewLoadbalancingController creates a new loadbalancing controller.
func NewLoadbalancingController(k8sClient K8sClientInterface, migrationController *MigrationController) *LoadbalancingController {
	return &LoadbalancingController{
		k8sClient:           k8sClient,
		migrationController: migrationController,
		jobs:                make(map[string]*LoadbalancingJob),
		defaults:            LoadLoadbalanceDefaults(nil),
		metrics: &types.LoadbalancingMetrics{
			TotalLoadbalancingJobs:  0,
			ActiveLoadbalancingJobs: 0,
		},
	}
}

// StartLoadbalancing initiates a new loadbalancing job
func (lc *LoadbalancingController) StartLoadbalancing(req *types.LoadbalancingRequest) (string, error) {
	// Validate request
	if err := lc.validateRequest(req); err != nil {
		return "", fmt.Errorf("invalid request: %w", err)
	}
	configDefaults := lc.defaults.applyDefaults(req)

	// Create loadbalancing job
	jobID := fmt.Sprintf("lb-%s", uuid.New().String()[:8])
	ctx, cancel := context.WithCancel(context.Background())

	job := &LoadbalancingJob{
		ID:      jobID,
		Request: req,
		Status:  types.LoadbalancingStatusPending,
		Details: &types.LoadbalancingDetails{
			CreatedAt:          time.Now(),
			PlannedMigrations:  make([]types.MigrationPlan, 0),
			ExecutedMigrations: make([]types.MigrationResult, 0),
			EffectState:        types.EffectStateNoneRecorded,
			ConfigDefaults:     configDefaults,
		},
		CreatedAt: time.Now(),
		ctx:       ctx,
		cancel:    cancel,
	}

	// Store job
	lc.jobsMux.Lock()
	lc.jobs[jobID] = job
	lc.metrics.TotalLoadbalancingJobs++
	lc.metrics.ActiveLoadbalancingJobs++
	lc.jobsMux.Unlock()

	// Start loadbalancing goroutine
	go lc.runLoadbalancing(job)

	log.Printf("Loadbalancing job %s started with strategy %s", jobID, req.Strategy)
	return jobID, nil
}

// validateRequest validates the loadbalancing request
func (lc *LoadbalancingController) validateRequest(req *types.LoadbalancingRequest) error {
	if req.Strategy == "" {
		req.Strategy = string(types.StrategyLoadSpreading)
	}

	// Validate strategy
	validStrategies := []string{
		string(types.StrategyLeastLoaded),
		string(types.StrategyLoadSpreading),
		string(types.StrategyStorageAware),
		string(types.StrategyWeighted),
		string(types.LBStrategyStorageIOBalanced),
		string(types.LBStrategyStorageAwareWeighted),
		// WHY: 노드별 Pod 개수 편차로 imbalance 를 판정하는 demo-friendly strategy.
		string(types.StrategyPodCount),
	}
	isValid := false
	for _, s := range validStrategies {
		if req.Strategy == s {
			isValid = true
			break
		}
	}
	if !isValid {
		return fmt.Errorf("invalid strategy: %s", req.Strategy)
	}

	// v2.13 item 7: 비어 있는 임계값은 StartLoadbalancing 에서 설정 기본값(LoadbalanceDefaults, env)으로 채우고
	// status.config_defaults 에 출처와 함께 남긴다(고정 숫자를 측정값처럼 쓰지 않는다).
	if req.ImbalanceMinPoints < 0 {
		return fmt.Errorf("imbalance_min_points must be >= 0")
	}
	return nil
}

// runLoadbalancing executes the loadbalancing workflow
func (lc *LoadbalancingController) runLoadbalancing(job *LoadbalancingJob) {
	defer func() {
		lc.jobsMux.Lock()
		lc.metrics.ActiveLoadbalancingJobs--
		now := time.Now()
		lc.metrics.LastLoadbalancingTime = &now
		lc.jobsMux.Unlock()
	}()

	// One-time execution (interval == 0)
	if job.Request.Interval == 0 {
		if err := lc.executeCycle(job); err != nil {
			log.Printf("Loadbalancing job %s failed: %v", job.ID, err)
			lc.jobsMux.Lock()
			job.Status = types.LoadbalancingStatusFailed
			job.Details.ErrorMessage = err.Error()
			completedAt := time.Now()
			job.Details.CompletedAt = &completedAt
			lc.jobsMux.Unlock()
			return
		}
		lc.jobsMux.Lock()
		job.Status = types.LoadbalancingStatusCompleted
		completedAt := time.Now()
		job.Details.CompletedAt = &completedAt
		lc.jobsMux.Unlock()
		log.Printf("Loadbalancing job %s completed", job.ID)
		return
	}

	// Periodic execution (interval > 0)
	ticker := time.NewTicker(time.Duration(job.Request.Interval) * time.Second)
	defer ticker.Stop()

	for {
		if err := lc.executeCycle(job); err != nil {
			log.Printf("Loadbalancing job %s failed: %v", job.ID, err)
			lc.jobsMux.Lock()
			job.Status = types.LoadbalancingStatusFailed
			job.Details.ErrorMessage = err.Error()
			completedAt := time.Now()
			job.Details.CompletedAt = &completedAt
			lc.jobsMux.Unlock()
			return
		}

		select {
		case <-job.ctx.Done():
			lc.jobsMux.Lock()
			job.Status = types.LoadbalancingStatusCancelled
			completedAt := time.Now()
			job.Details.CompletedAt = &completedAt
			lc.jobsMux.Unlock()
			log.Printf("Loadbalancing job %s cancelled", job.ID)
			return
		case <-ticker.C:
			// Continue to next cycle
		}
	}
}

// executeCycle executes one cycle of loadbalancing.
//
// v2.13 item 7: 계획 → before 실측 → 이동(각각 migration closed loop, 끝날 때까지) → 마지막 이동 완료 뒤 전체 구간
// after 실측으로 효과 판정. 이동 직후 상태를 다시 읽어 "개선" 으로 보고하던 단계는 없앴다.
func (lc *LoadbalancingController) executeCycle(job *LoadbalancingJob) error {
	// Phase 1: Analyze cluster state
	lc.jobsMux.Lock()
	job.Status = types.LoadbalancingStatusAnalyzing
	job.cycle++
	lc.jobsMux.Unlock()

	clusterState, err := lc.analyzeClusterState(job)
	if err != nil {
		return fmt.Errorf("failed to analyze cluster state: %w", err)
	}

	lc.jobsMux.Lock()
	job.Details.InitialState = *clusterState
	lc.jobsMux.Unlock()

	// Phase 2: Calculate migration plan
	migrationPlan, planReason, err := lc.planCycle(job, clusterState)
	if err != nil {
		return fmt.Errorf("failed to calculate migration plan: %w", err)
	}

	lc.jobsMux.Lock()
	job.Details.PlannedMigrations = migrationPlan
	job.Details.PodsToMigrate = int32(len(migrationPlan))
	job.Details.PlanReason = planReason
	lc.jobsMux.Unlock()

	nodes := candidateNodeNames(job, clusterState)
	moves, judge := lc.deps()
	if len(migrationPlan) == 0 {
		if planReason == "" {
			planReason = "cluster is already balanced for strategy " + job.Request.Strategy
		}
		log.Printf("Loadbalancing job %s: no move planned: %s", job.ID, planReason)
		lc.judgeLoadbalanceEffect(job, judge, types.OperatorEffectSample{UnavailableReason: "no move planned: " + planReason}, nodes, nil, 0)
		return nil
	}

	// Phase 3: before 실측(첫 이동 직전) → 이동
	before := types.OperatorEffectSample{UnavailableReason: "loadbalance effect judge (metrics.k8s.io) is not configured"}
	if judge != nil {
		ctx, cancel := context.WithTimeout(job.ctx, 45*time.Second)
		before = judge.CaptureLoadbalanceBefore(ctx, nodes)
		cancel()
	}
	lc.jobsMux.Lock()
	job.Status = types.LoadbalancingStatusExecuting
	lc.jobsMux.Unlock()

	outcomes := lc.executeMigrations(job, moves, migrationPlan)

	// Phase 4: 효과 판정(마지막 이동 완료 뒤 전체 after 구간). 판정 중에도 job 은 executing 이다.
	lc.judgeLoadbalanceEffect(job, judge, before, nodes, outcomes, len(migrationPlan))
	return nil
}

// planCycle 은 측정 편차 모드(ImbalanceMinPoints>0, load_spreading)면 편차 계획을, 아니면 전략별 계획을 만든다.
func (lc *LoadbalancingController) planCycle(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, string, error) {
	if job.Request.ImbalanceMinPoints > 0 && types.LoadbalancingStrategy(job.Request.Strategy) == types.StrategyLoadSpreading {
		plan, reason := lc.calculateSpreadPlan(job, state)
		return plan, reason, nil
	}
	plan, err := lc.calculateMigrationPlan(job, state)
	return plan, "", err
}

// analyzeClusterState analyzes the current resource utilization of the cluster
func (lc *LoadbalancingController) analyzeClusterState(job *LoadbalancingJob) (*types.ClusterState, error) {
	ctx := context.Background()

	// Get all nodes in cluster
	nodes, err := lc.k8sClient.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}

	clusterState := &types.ClusterState{
		Timestamp: time.Now(),
		Nodes:     make([]types.NodeState, 0),
	}

	// Filter nodes based on request
	targetNodesMap := make(map[string]bool)
	if len(job.Request.TargetNodes) > 0 {
		for _, nodeName := range job.Request.TargetNodes {
			targetNodesMap[nodeName] = true
		}
	}

	// Analyze each node
	for _, node := range nodes {
		// Skip if not in target nodes
		if len(targetNodesMap) > 0 && !targetNodesMap[node] {
			continue
		}

		nodeState, err := lc.getNodeState(ctx, node)
		if err != nil {
			log.Printf("Warning: Failed to get state for node %s: %v", node, err)
			// v2.13 item 7: 측정하지 못한 노드는 0 으로 넣지 않고 빼며, 사유를 상태에 남긴다.
			if clusterState.ExcludedNodes == nil {
				clusterState.ExcludedNodes = map[string]string{}
			}
			clusterState.ExcludedNodes[node] = err.Error()
			continue
		}

		clusterState.Nodes = append(clusterState.Nodes, *nodeState)
		clusterState.TotalPods += nodeState.PodCount
	}

	// Calculate balance score
	clusterState.BalanceScore, clusterState.BalanceScoreBasis = lc.balanceScore(clusterState)

	return clusterState, nil
}

// getNodeState gets the resource state of a single node
func (lc *LoadbalancingController) getNodeState(ctx context.Context, nodeName string) (*types.NodeState, error) {
	// Get node metrics
	cpuPercent, memoryPercent, err := lc.k8sClient.GetNodeMetrics(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node metrics: %w", err)
	}

	// Get node capacity
	cpuCapacity, memoryCapacity, gpuCapacity, err := lc.k8sClient.GetNodeCapacity(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get node capacity: %w", err)
	}

	// Get pod count on node
	podCount, err := lc.k8sClient.GetNodePodCount(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod count: %w", err)
	}

	// Get node layer label
	layer, err := lc.k8sClient.GetNodeLabel(ctx, nodeName, "layer")
	if err != nil {
		layer = ""
	}

	// Get GPU utilization for node. 측정하지 못하면 GPUMeasured=false(값 0 은 측정값이 아님).
	gpuPercent, gpuMeasured := int32(0), false
	if gpuCapacity > 0 {
		gpuUtil, err := lc.k8sClient.GetNodeGPUUtilization(ctx, nodeName)
		if err == nil {
			gpuPercent, gpuMeasured = gpuUtil, true
		}
	}

	// Get Storage I/O metrics for AI/ML workloads. 측정하지 못하면 StorageMeasured=false.
	storageReadMBps := int64(0)
	storageWriteMBps := int64(0)
	storageIOPS := int64(0)
	storageUtilization := int32(0)
	storageMeasured := false
	readMBps, writeMBps, iops, util, err := lc.k8sClient.GetNodeStorageMetrics(ctx, nodeName)
	if err == nil {
		storageReadMBps = readMBps
		storageWriteMBps = writeMBps
		storageIOPS = iops
		storageUtilization = util
		storageMeasured = true
	}

	return &types.NodeState{
		NodeName:           nodeName,
		CPUPercent:         cpuPercent,
		MemoryPercent:      memoryPercent,
		GPUPercent:         gpuPercent,
		PodCount:           podCount,
		CPUCapacity:        cpuCapacity,
		MemoryCapacity:     memoryCapacity,
		GPUCapacity:        gpuCapacity,
		Layer:              layer,
		StorageReadMBps:    storageReadMBps,
		StorageWriteMBps:   storageWriteMBps,
		StorageIOPS:        storageIOPS,
		StorageUtilization: storageUtilization,
		GPUMeasured:        gpuMeasured,
		StorageMeasured:    storageMeasured,
	}, nil
}

// calculateBalanceScore calculates a balance score (0-100) for the cluster (higher is more balanced).
func (lc *LoadbalancingController) calculateBalanceScore(state *types.ClusterState) float64 {
	score, _ := lc.balanceScore(state)
	return score
}

// balanceScore 는 자원별 변동계수(CV)의 가중 평균으로 0-100 점수를 낸다. 가중치: CPU 20, Memory 20, GPU 15, Pod 15,
// Storage I/O 30. v2.13 item 7: GPU·스토리지는 실측된 노드만으로 CV 를 계산하고, 실측 노드가 2개 미만이면 그 자원은
// 점수에서 빼고 나머지 가중치로 정규화한다(미측정 = 0 으로 넣지 않는다). basis 에 쓴 자원과 뺀 자원을 남긴다.
func (lc *LoadbalancingController) balanceScore(state *types.ClusterState) (float64, string) {
	if len(state.Nodes) == 0 {
		return 100.0, "no measured nodes"
	}
	type part struct {
		name   string
		weight float64
		cv     func() (float64, []string)
	}
	parts := []part{
		{"cpu", 0.20, func() (float64, []string) { return lc.measuredCV(state.Nodes, "cpu") }},
		{"memory", 0.20, func() (float64, []string) { return lc.measuredCV(state.Nodes, "memory") }},
		{"gpu", 0.15, func() (float64, []string) { return lc.measuredCV(state.Nodes, "gpu") }},
		{"pod", 0.15, func() (float64, []string) { return lc.measuredCV(state.Nodes, "pod") }},
		{"storage", 0.30, func() (float64, []string) {
			r, miss := lc.measuredCV(state.Nodes, "storage_read")
			w, _ := lc.measuredCV(state.Nodes, "storage_write")
			i, _ := lc.measuredCV(state.Nodes, "storage_iops")
			return (r + w + i) / 3.0, miss
		}},
	}
	var used, excluded []string
	sum, weights := 0.0, 0.0
	for _, p := range parts {
		cv, missing := p.cv()
		measured := len(state.Nodes) - len(missing)
		if measured < 2 && len(state.Nodes) >= 2 || measured == 0 {
			excluded = append(excluded, fmt.Sprintf("%s(unmeasured on %s)", p.name, strings.Join(missing, ",")))
			continue
		}
		if len(missing) > 0 {
			used = append(used, fmt.Sprintf("%s(measured nodes only; unmeasured %s)", p.name, strings.Join(missing, ",")))
		} else {
			used = append(used, p.name)
		}
		sum += p.weight * cv
		weights += p.weight
	}
	basis := "cv of " + strings.Join(used, ", ")
	if len(excluded) > 0 {
		basis += "; excluded " + strings.Join(excluded, ", ")
	}
	if weights == 0 {
		return 100.0, basis
	}
	return math.Max(0, 100.0*(1.0-sum/weights)), basis
}

// measuredCV 는 그 자원을 실측한 노드만으로 CV 를 계산하고, 미측정 노드 이름을 돌려준다.
func (lc *LoadbalancingController) measuredCV(nodes []types.NodeState, resourceType string) (float64, []string) {
	var measured []types.NodeState
	var missing []string
	for _, n := range nodes {
		ok := true
		switch resourceType {
		case "gpu":
			ok = n.GPUMeasured
		case "storage_read", "storage_write", "storage_iops", "storage_util":
			ok = n.StorageMeasured
		}
		if ok {
			measured = append(measured, n)
		} else {
			missing = append(missing, n.NodeName)
		}
	}
	return lc.calculateCoefficientOfVariation(measured, resourceType), missing
}

// calculateCoefficientOfVariation calculates the coefficient of variation for a resource over the given nodes
// (callers pass measured nodes only — see measuredCV).
func (lc *LoadbalancingController) calculateCoefficientOfVariation(nodes []types.NodeState, resourceType string) float64 {
	if len(nodes) == 0 {
		return 0.0
	}

	values := make([]float64, 0, len(nodes))
	for _, node := range nodes {
		var val float64
		switch resourceType {
		case "cpu":
			val = float64(node.CPUPercent)
		case "memory":
			val = float64(node.MemoryPercent)
		case "gpu":
			val = float64(node.GPUPercent)
		case "pod":
			val = float64(node.PodCount)
		case "storage_read":
			val = float64(node.StorageReadMBps)
		case "storage_write":
			val = float64(node.StorageWriteMBps)
		case "storage_iops":
			val = float64(node.StorageIOPS)
		case "storage_util":
			val = float64(node.StorageUtilization)
		}
		values = append(values, val)
	}

	sum := 0.0
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))
	if mean == 0 {
		return 0.0
	}
	variance := 0.0
	for _, v := range values {
		diff := v - mean
		variance += diff * diff
	}
	variance /= float64(len(values))
	return math.Sqrt(variance) / mean
}

// calculateMigrationPlan calculates which pods should be migrated to which nodes
func (lc *LoadbalancingController) calculateMigrationPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	strategy := types.LoadbalancingStrategy(job.Request.Strategy)

	switch strategy {
	case types.StrategyLeastLoaded:
		return lc.calculateLeastLoadedPlan(job, state)
	case types.StrategyLoadSpreading:
		return lc.calculateLoadSpreadingPlan(job, state)
	case types.StrategyStorageAware:
		return lc.calculateStorageAwarePlan(job, state)
	case types.StrategyWeighted:
		return lc.calculateWeightedPlan(job, state)
	case types.LBStrategyStorageIOBalanced:
		return lc.calculateStorageIOBalancedPlan(job, state)
	case types.LBStrategyStorageAwareWeighted:
		return lc.calculateStorageAwareWeightedPlan(job, state)
	case types.StrategyPodCount:
		return lc.calculatePodCountPlan(job, state)
	default:
		return nil, fmt.Errorf("unsupported strategy: %s", strategy)
	}
}

// calculatePodCountPlan 는 노드별 Pod 개수 편차만으로 migration plan 을 생성한다.
//
// WHY: 데모 환경처럼 노드 CPU/Memory 사용률이 모두 낮은 경우 기존 strategy 들은 모두
//
//	"Cluster is already balanced" 로 판정해 migration 이 발생하지 않는다. Pod 개수
//	편차를 직접 본다.
//
// 동작:
//
//  1. job.Request.Namespace 가 비어 있지 않으면 해당 namespace 의 Pod 만, 비어 있으면
//     모든 Pod 을 노드별로 카운트한다.
//  2. 평균 대비 +1 초과 노드(source) 와 평균 미만 노드(target) 를 추려 source 의 Pod 을
//     target 으로 옮기는 plan 을 만든다.
//  3. MaxMigrationsPerCycle 으로 상한을 둔다(없으면 1).
func (lc *LoadbalancingController) calculatePodCountPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	ctx := context.Background()
	plan := make([]types.MigrationPlan, 0)

	if len(state.Nodes) < 2 {
		return plan, nil
	}

	type nodeCount struct {
		Name  string
		Count int32
	}
	per := make([]nodeCount, 0, len(state.Nodes))
	totalCount := int32(0)
	for _, n := range state.Nodes {
		// Pod 카운트는 namespace 필터를 반영해 다시 계산한다.
		pods, err := lc.k8sClient.ListPodsOnNode(ctx, n.NodeName)
		if err != nil {
			log.Printf("[pod_count] WARN list pods failed for node %s: %v", n.NodeName, err)
			continue
		}
		cnt := int32(0)
		for _, p := range pods {
			if job.Request.Namespace != "" && p.Namespace != job.Request.Namespace {
				continue
			}
			cnt++
		}
		per = append(per, nodeCount{Name: n.NodeName, Count: cnt})
		totalCount += cnt
	}

	if len(per) < 2 || totalCount == 0 {
		return plan, nil
	}
	mean := float64(totalCount) / float64(len(per))

	// 정렬: source 후보(많은 순), target 후보(적은 순)
	sort.Slice(per, func(i, j int) bool { return per[i].Count > per[j].Count })

	// imbalance 임계 = max(1, ceil(mean*0.5)). namespace 가 비어 있는 cluster-wide
	// 모드는 자연 편차가 크므로 임계를 ceil(mean*0.5) 로 두고, namespace 한정 모드는
	// 작은 차이도 잡도록 1 로 한다.
	threshold := int32(1)
	if job.Request.Namespace == "" {
		// cluster-wide: 설정 비율(LOADBALANCE_POD_COUNT_THRESHOLD_RATIO, 기본 0.5) 이상 편차만 imbalance 로 본다.
		t := int32(math.Ceil(mean * lc.defaults.PodCountThresholdRatio))
		if t > threshold {
			threshold = t
		}
	}

	maxMig := job.Request.MaxMigrationsPerCycle
	if maxMig <= 0 {
		maxMig = 1
	}

	// target 후보는 적은 쪽부터
	targets := make([]nodeCount, len(per))
	copy(targets, per)
	sort.Slice(targets, func(i, j int) bool { return targets[i].Count < targets[j].Count })

	migCount := int32(0)
	for _, src := range per {
		if migCount >= maxMig {
			break
		}
		// imbalance 임계 미달 source 는 skip
		if float64(src.Count) <= mean+float64(threshold-1) {
			continue
		}

		// 적합한 target 선정: src 와 다른 노드 중 가장 Pod 적은 노드
		var tgt string
		for _, t := range targets {
			if t.Name == src.Name {
				continue
			}
			tgt = t.Name
			break
		}
		if tgt == "" {
			continue
		}

		// 실제 옮길 Pod 선정: src 노드의 namespace-매칭 Pod 중 하나(closed loop 실행기가 있으면 이동 가능 파드만)
		pods := lc.candidatePods(ctx, src.Name, job.Request.Namespace)
		var pickedPod *types.PodRef
		for i := range pods {
			p := pods[i]
			if job.Request.Namespace != "" && p.Namespace != job.Request.Namespace {
				continue
			}
			// system/control 컴포넌트는 회피한다.
			if p.Namespace == "kube-system" || p.Namespace == "apollo" {
				continue
			}
			pickedPod = &p
			break
		}
		if pickedPod == nil {
			continue
		}

		plan = append(plan, types.MigrationPlan{
			PodName:      pickedPod.Name,
			PodNamespace: pickedPod.Namespace,
			SourceNode:   src.Name,
			TargetNode:   tgt,
			Reason: fmt.Sprintf("pod_count imbalance: source=%s has %d pods, target=%s has fewest, mean=%.1f, threshold=%d",
				src.Name, src.Count, tgt, mean, threshold),
			Priority: int32(100 - migCount),
		})
		migCount++
	}

	return plan, nil
}

// calculateLoadSpreadingPlan calculates a plan to spread load evenly across nodes
func (lc *LoadbalancingController) calculateLoadSpreadingPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	ctx := context.Background()
	plan := make([]types.MigrationPlan, 0)

	// Sort nodes by load (highest first)
	sortedNodes := make([]types.NodeState, len(state.Nodes))
	copy(sortedNodes, state.Nodes)
	sort.Slice(sortedNodes, func(i, j int) bool {
		loadI := float64(sortedNodes[i].CPUPercent+sortedNodes[i].MemoryPercent) / 2.0
		loadJ := float64(sortedNodes[j].CPUPercent+sortedNodes[j].MemoryPercent) / 2.0
		return loadI > loadJ
	})

	// Identify overloaded nodes
	overloadedNodes := make([]types.NodeState, 0)
	underloadedNodes := make([]types.NodeState, 0)

	for _, node := range sortedNodes {
		avgLoad := float64(node.CPUPercent+node.MemoryPercent) / 2.0
		if avgLoad > float64(job.Request.CPUThreshold) {
			overloadedNodes = append(overloadedNodes, node)
		} else if avgLoad < float64(job.Request.UnderloadThreshold) { // 설정 underload_threshold(기본 50, config_defaults)
			underloadedNodes = append(underloadedNodes, node)
		}
	}

	// If no overloaded nodes or no underloaded nodes, no migration needed
	if len(overloadedNodes) == 0 || len(underloadedNodes) == 0 {
		return plan, nil
	}

	// For each overloaded node, find pods to migrate
	migrationsCount := 0
	for _, sourceNode := range overloadedNodes {
		if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
			break
		}

		// Get pods on this node (closed loop 실행기가 있으면 이동 가능 파드만, namespace 필터 반영)
		filteredPods := lc.candidatePods(ctx, sourceNode.NodeName, job.Request.Namespace)

		// Try to migrate some pods
		for _, pod := range filteredPods {
			if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
				break
			}

			// Find best target node (least loaded)
			targetNode := underloadedNodes[0].NodeName

			plan = append(plan, types.MigrationPlan{
				PodName:      pod.Name,
				PodNamespace: pod.Namespace,
				SourceNode:   sourceNode.NodeName,
				TargetNode:   targetNode,
				Reason: fmt.Sprintf("Source node overloaded (%.1f%% > %d%%), target node %s underloaded (< %d%%)",
					float64(sourceNode.CPUPercent+sourceNode.MemoryPercent)/2.0, job.Request.CPUThreshold, targetNode, job.Request.UnderloadThreshold),
				Priority: int32(100 - migrationsCount),
			})

			migrationsCount++
		}
	}

	return plan, nil
}

// calculateLeastLoadedPlan moves pods to least loaded nodes
func (lc *LoadbalancingController) calculateLeastLoadedPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	// Similar to load spreading but always targets the absolute least loaded node
	return lc.calculateLoadSpreadingPlan(job, state)
}

// calculateStorageAwarePlan prioritizes storage layer nodes
func (lc *LoadbalancingController) calculateStorageAwarePlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	// Filter for storage layer nodes
	storageNodes := make([]types.NodeState, 0)
	for _, node := range state.Nodes {
		if node.Layer == "storage" {
			storageNodes = append(storageNodes, node)
		}
	}

	if len(storageNodes) == 0 {
		log.Printf("Warning: No storage layer nodes found, falling back to load spreading")
		return lc.calculateLoadSpreadingPlan(job, state)
	}

	// Use load spreading on storage nodes only
	storageState := &types.ClusterState{
		Timestamp: state.Timestamp,
		Nodes:     storageNodes,
		TotalPods: 0,
	}
	for _, node := range storageNodes {
		storageState.TotalPods += node.PodCount
	}

	return lc.calculateLoadSpreadingPlan(job, storageState)
}

// calculateWeightedPlan uses weighted combination of all resources
func (lc *LoadbalancingController) calculateWeightedPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	// TODO: Implement weighted strategy
	// For now, fall back to load spreading
	return lc.calculateLoadSpreadingPlan(job, state)
}

// calculateStorageIOBalancedPlan balances nodes based on Storage I/O metrics
// This strategy is designed for AI/ML workloads with heavy data loading requirements
func (lc *LoadbalancingController) calculateStorageIOBalancedPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	ctx := context.Background()
	plan := make([]types.MigrationPlan, 0)

	// v2.13 item 7: 스토리지 I/O 를 실측한 노드만 비교한다(미측정 노드를 "I/O 0 = 여유" 목적지로 쓰지 않는다).
	sortedNodes := make([]types.NodeState, 0, len(state.Nodes))
	for _, n := range state.Nodes {
		if n.StorageMeasured {
			sortedNodes = append(sortedNodes, n)
		}
	}
	if len(sortedNodes) < 2 {
		log.Printf("Loadbalancing: storage I/O measured on %d node(s); storage_io_balanced needs 2+ measured nodes, no plan", len(sortedNodes))
		return plan, nil
	}
	sort.Slice(sortedNodes, func(i, j int) bool {
		ioI := sortedNodes[i].StorageReadMBps + sortedNodes[i].StorageWriteMBps
		ioJ := sortedNodes[j].StorageReadMBps + sortedNodes[j].StorageWriteMBps
		return ioI > ioJ
	})

	// Identify nodes with high and low Storage I/O
	highIONodes := make([]types.NodeState, 0)
	lowIONodes := make([]types.NodeState, 0)

	for _, node := range sortedNodes {
		totalIO := node.StorageReadMBps + node.StorageWriteMBps
		if node.StorageReadMBps > job.Request.StorageReadThreshold ||
			node.StorageWriteMBps > job.Request.StorageWriteThreshold ||
			node.StorageIOPS > job.Request.StorageIOPSThreshold {
			highIONodes = append(highIONodes, node)
		} else if totalIO < (job.Request.StorageReadThreshold+job.Request.StorageWriteThreshold)/2 {
			lowIONodes = append(lowIONodes, node)
		}
	}

	if len(highIONodes) == 0 || len(lowIONodes) == 0 {
		log.Printf("Loadbalancing: Storage I/O is already balanced")
		return plan, nil
	}

	// Migrate pods from high I/O nodes to low I/O nodes
	migrationsCount := 0
	for _, sourceNode := range highIONodes {
		if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
			break
		}

		pods := lc.candidatePods(ctx, sourceNode.NodeName, job.Request.Namespace)

		for _, pod := range pods {
			if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
				break
			}

			// Find target node with lowest I/O
			targetNode := lowIONodes[0].NodeName

			plan = append(plan, types.MigrationPlan{
				PodName:      pod.Name,
				PodNamespace: pod.Namespace,
				SourceNode:   sourceNode.NodeName,
				TargetNode:   targetNode,
				Reason: fmt.Sprintf("High Storage I/O on source (Read: %dMB/s, Write: %dMB/s, IOPS: %d)",
					sourceNode.StorageReadMBps, sourceNode.StorageWriteMBps, sourceNode.StorageIOPS),
				Priority: int32(100 - migrationsCount),
			})

			migrationsCount++
		}
	}

	return plan, nil
}

// calculateStorageAwareWeightedPlan combines compute and storage I/O metrics
// Uses weighted scoring: CPU (25%), Memory (25%), GPU (20%), Storage I/O (30%)
func (lc *LoadbalancingController) calculateStorageAwareWeightedPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, error) {
	ctx := context.Background()
	plan := make([]types.MigrationPlan, 0)

	// Calculate weighted load score for each node
	type nodeScore struct {
		node  types.NodeState
		score float64
	}
	scoredNodes := make([]nodeScore, 0, len(state.Nodes))

	for _, node := range state.Nodes {
		// Normalize metrics (0-1 scale). v2.13 item 7: 미측정 GPU·스토리지는 0 으로 넣지 않고 그 항목을 빼고
		// 남은 가중치로 정규화한다.
		score, weights := 0.25*float64(node.CPUPercent)/100.0+0.25*float64(node.MemoryPercent)/100.0, 0.50
		if node.GPUMeasured {
			score += 0.20 * float64(node.GPUPercent) / 100.0
			weights += 0.20
		}
		if node.StorageMeasured {
			readNorm := float64(node.StorageReadMBps) / float64(job.Request.StorageReadThreshold)
			writeNorm := float64(node.StorageWriteMBps) / float64(job.Request.StorageWriteThreshold)
			iopsNorm := float64(node.StorageIOPS) / float64(job.Request.StorageIOPSThreshold)
			score += 0.30 * (readNorm + writeNorm + iopsNorm) / 3.0
			weights += 0.30
		}
		score /= weights

		scoredNodes = append(scoredNodes, nodeScore{node: node, score: score})
	}

	// Sort by score (highest first = most loaded)
	sort.Slice(scoredNodes, func(i, j int) bool {
		return scoredNodes[i].score > scoredNodes[j].score
	})

	// Identify overloaded and underloaded nodes (설정 LOADBALANCE_WEIGHTED_OVERLOAD/UNDERLOAD_SCORE, 기본 0.8/0.4)
	overloadedNodes := make([]nodeScore, 0)
	underloadedNodes := make([]nodeScore, 0)

	for _, ns := range scoredNodes {
		if ns.score > lc.defaults.WeightedOverload {
			overloadedNodes = append(overloadedNodes, ns)
		} else if ns.score < lc.defaults.WeightedUnderload {
			underloadedNodes = append(underloadedNodes, ns)
		}
	}

	if len(overloadedNodes) == 0 || len(underloadedNodes) == 0 {
		log.Printf("Loadbalancing: Cluster is balanced (weighted score)")
		return plan, nil
	}

	// Migrate pods from overloaded to underloaded nodes
	migrationsCount := 0
	for _, source := range overloadedNodes {
		if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
			break
		}

		pods := lc.candidatePods(ctx, source.node.NodeName, job.Request.Namespace)

		for _, pod := range pods {
			if migrationsCount >= int(job.Request.MaxMigrationsPerCycle) {
				break
			}

			// Target: lowest scored node
			target := underloadedNodes[0]

			plan = append(plan, types.MigrationPlan{
				PodName:      pod.Name,
				PodNamespace: pod.Namespace,
				SourceNode:   source.node.NodeName,
				TargetNode:   target.node.NodeName,
				Reason: fmt.Sprintf("Weighted score %.2f > %.2f (CPU: %d%%, Mem: %d%%, GPU measured=%v %d%%, Storage measured=%v %dMB/s)",
					source.score, lc.defaults.WeightedOverload, source.node.CPUPercent, source.node.MemoryPercent,
					source.node.GPUMeasured, source.node.GPUPercent, source.node.StorageMeasured, source.node.StorageReadMBps+source.node.StorageWriteMBps),
				Priority:             int32(100 - migrationsCount),
				EstimatedImprovement: source.score - target.score,
			})

			migrationsCount++
		}
	}

	return plan, nil
}

// executeMigrations executes the migration plan.
//
// v2.13 item 7: 각 이동은 LoadbalanceMoveExecutor 로 migration closed loop(ActionPlan → cooldown·안티 진동·P3·P6)를
// 거쳐 실행되고 최종 상태까지 기다린다. ActionResult succeeded 일 때만 성공으로 센다. 실행기가 없으면 이동하지 않고
// skipped 로 남긴다(MigrationController 직접 호출로 cooldown/안티 진동을 우회하지 않는다).
func (lc *LoadbalancingController) executeMigrations(job *LoadbalancingJob, moves LoadbalanceMoveExecutor, plan []types.MigrationPlan) []LoadbalanceMoveOutcome {
	results := make([]types.MigrationResult, 0, len(plan))
	outcomes := make([]LoadbalanceMoveOutcome, 0, len(plan))

	sort.Slice(plan, func(i, j int) bool {
		return plan[i].Priority > plan[j].Priority
	})

	lc.jobsMux.RLock()
	cycle := job.cycle
	lc.jobsMux.RUnlock()
	for _, migration := range plan {
		startTime := time.Now()
		var out LoadbalanceMoveOutcome
		if moves == nil {
			out = LoadbalanceMoveOutcome{Status: "skipped", Reason: "migration closed loop is not configured (MIGRATION_CLOSED_LOOP_ENABLED=true required); " +
				"loadbalance does not migrate around the closed loop cooldown / anti-oscillation guard"}
		} else {
			out = moves.ExecuteMove(job.ctx, LoadbalanceMove{JobID: job.ID, Cycle: cycle, Plan: migration, TriggerResource: job.Request.TriggerResource})
		}
		endTime := time.Now()
		if out.FinishedAt.IsZero() {
			out.FinishedAt = endTime
		}
		out.fillMove(migration)
		status := moveResultStatus(out)
		result := types.MigrationResult{
			MigrationID:  out.ActionID,
			ActionID:     out.ActionID,
			ActionStatus: out.Status,
			PodName:      migration.PodName,
			PodNamespace: migration.PodNamespace,
			SourceNode:   migration.SourceNode,
			TargetNode:   migration.TargetNode,
			Status:       status,
			StartTime:    startTime,
			EndTime:      endTime,
			Duration:     endTime.Sub(startTime).Seconds(),
		}
		if status != "success" {
			result.ErrorMessage = out.Reason
		}
		log.Printf("trace_id=%s Loadbalancing %s move %s/%s %s -> %s: %s (action %s status=%s) %s", orDash(out.TraceID), job.ID,
			migration.PodNamespace, migration.PodName, migration.SourceNode, migration.TargetNode, status, orDash(out.ActionID), out.Status, out.Reason)

		lc.jobsMux.Lock()
		switch status {
		case "success":
			job.Details.SuccessfulMigrations++
			lc.metrics.SuccessfulMigrations++
			lc.metrics.TotalMigrationsExecuted++
		case "failed":
			job.Details.FailedMigrations++
			lc.metrics.FailedMigrations++
			lc.metrics.TotalMigrationsExecuted++
		default:
			job.Details.SkippedMigrations++
			lc.metrics.SkippedMigrations++
		}
		results = append(results, result)
		job.Details.ExecutedMigrations = append([]types.MigrationResult(nil), results...)
		lc.jobsMux.Unlock()
		outcomes = append(outcomes, out)
		if job.ctx.Err() != nil {
			break
		}
	}
	return outcomes
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// calculateImprovement calculates the improvement in resource utilization
func (lc *LoadbalancingController) calculateImprovement(before, after *types.ClusterState) *types.ResourceImprovement {
	return &types.ResourceImprovement{
		CPUVarianceBefore:       lc.calculateCoefficientOfVariation(before.Nodes, "cpu"),
		CPUVarianceAfter:        lc.calculateCoefficientOfVariation(after.Nodes, "cpu"),
		MemoryVarianceBefore:    lc.calculateCoefficientOfVariation(before.Nodes, "memory"),
		MemoryVarianceAfter:     lc.calculateCoefficientOfVariation(after.Nodes, "memory"),
		GPUVarianceBefore:       lc.calculateCoefficientOfVariation(before.Nodes, "gpu"),
		GPUVarianceAfter:        lc.calculateCoefficientOfVariation(after.Nodes, "gpu"),
		BalanceScoreImprovement: after.BalanceScore - before.BalanceScore,

		// Storage I/O variance improvements
		StorageReadVarianceBefore:  lc.calculateCoefficientOfVariation(before.Nodes, "storage_read"),
		StorageReadVarianceAfter:   lc.calculateCoefficientOfVariation(after.Nodes, "storage_read"),
		StorageWriteVarianceBefore: lc.calculateCoefficientOfVariation(before.Nodes, "storage_write"),
		StorageWriteVarianceAfter:  lc.calculateCoefficientOfVariation(after.Nodes, "storage_write"),
		StorageIOPSVarianceBefore:  lc.calculateCoefficientOfVariation(before.Nodes, "storage_iops"),
		StorageIOPSVarianceAfter:   lc.calculateCoefficientOfVariation(after.Nodes, "storage_iops"),
	}
}

// cloneLoadbalancingDetails returns a deep copy of d so callers outside the lock
// cannot race with executeLoadbalancing which appends to ExecutedMigrations,
// PlannedMigrations, and sets ResourceImprovement under jobsMux.Lock.
func cloneLoadbalancingDetails(d *types.LoadbalancingDetails) *types.LoadbalancingDetails {
	if d == nil {
		return nil
	}
	c := *d // shallow copy — scalar fields + value-type stats
	if d.UpdatedAt != nil {
		t := *d.UpdatedAt
		c.UpdatedAt = &t
	}
	if d.CompletedAt != nil {
		t := *d.CompletedAt
		c.CompletedAt = &t
	}
	// InitialState.Nodes is a []NodeState slice (value elements — no sub-slices/maps).
	if d.InitialState.Nodes != nil {
		nodes := make([]types.NodeState, len(d.InitialState.Nodes))
		copy(nodes, d.InitialState.Nodes)
		c.InitialState.Nodes = nodes
	}
	// PlannedMigrations: populated during analysis.
	if d.PlannedMigrations != nil {
		c.PlannedMigrations = make([]types.MigrationPlan, len(d.PlannedMigrations))
		copy(c.PlannedMigrations, d.PlannedMigrations)
	}
	// ExecutedMigrations: appended to during execution.
	if d.ExecutedMigrations != nil {
		c.ExecutedMigrations = make([]types.MigrationResult, len(d.ExecutedMigrations))
		copy(c.ExecutedMigrations, d.ExecutedMigrations)
	}
	if d.InitialState.ExcludedNodes != nil {
		m := make(map[string]string, len(d.InitialState.ExcludedNodes))
		for k, v := range d.InitialState.ExcludedNodes {
			m[k] = v
		}
		c.InitialState.ExcludedNodes = m
	}
	if d.ConfigDefaults != nil {
		m := make(map[string]string, len(d.ConfigDefaults))
		for k, v := range d.ConfigDefaults {
			m[k] = v
		}
		c.ConfigDefaults = m
	}
	if d.RollbackMigrations != nil {
		c.RollbackMigrations = make([]types.MigrationResult, len(d.RollbackMigrations))
		copy(c.RollbackMigrations, d.RollbackMigrations)
	}
	c.Effect = d.Effect.Clone()
	// ResourceImprovement is a pointer to a pure-scalar struct.
	if d.ResourceImprovement != nil {
		ri := *d.ResourceImprovement
		c.ResourceImprovement = &ri
	}
	return &c
}

// GetLoadbalancingJob retrieves a loadbalancing job by ID
func (lc *LoadbalancingController) GetLoadbalancingJob(jobID string) (*types.LoadbalancingResponse, error) {
	lc.jobsMux.RLock()
	job, exists := lc.jobs[jobID]
	var details *types.LoadbalancingDetails
	var status types.LoadbalancingStatus
	var id string
	if exists {
		details = cloneLoadbalancingDetails(job.Details)
		status = job.Status
		id = job.ID
	}
	lc.jobsMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("loadbalancing job not found: %s", jobID)
	}

	return &types.LoadbalancingResponse{
		LoadbalancingID: id,
		Status:          status,
		Message:         lc.getStatusMessage(status),
		Details:         details,
	}, nil
}

// ListLoadbalancingJobs lists all loadbalancing jobs
func (lc *LoadbalancingController) ListLoadbalancingJobs() []*types.LoadbalancingResponse {
	lc.jobsMux.RLock()
	defer lc.jobsMux.RUnlock()

	result := make([]*types.LoadbalancingResponse, 0, len(lc.jobs))
	for _, job := range lc.jobs {
		result = append(result, &types.LoadbalancingResponse{
			LoadbalancingID: job.ID,
			Status:          job.Status,
			Message:         lc.getStatusMessage(job.Status),
			Details:         cloneLoadbalancingDetails(job.Details),
		})
	}
	return result
}

// CancelLoadbalancing cancels a running loadbalancing job
func (lc *LoadbalancingController) CancelLoadbalancing(jobID string) error {
	lc.jobsMux.RLock()
	job, exists := lc.jobs[jobID]
	lc.jobsMux.RUnlock()

	if !exists {
		return fmt.Errorf("loadbalancing job not found: %s", jobID)
	}

	if job.Status == types.LoadbalancingStatusCompleted ||
		job.Status == types.LoadbalancingStatusFailed ||
		job.Status == types.LoadbalancingStatusCancelled {
		return fmt.Errorf("cannot cancel loadbalancing job in status: %s", job.Status)
	}

	job.cancel()
	log.Printf("Loadbalancing job %s cancelled", jobID)
	return nil
}

// GetMetrics returns loadbalancing metrics
func (lc *LoadbalancingController) GetMetrics() *types.LoadbalancingMetrics {
	lc.jobsMux.RLock()
	defer lc.jobsMux.RUnlock()

	// Create a copy to avoid race conditions
	metrics := *lc.metrics
	return &metrics
}

// getStatusMessage returns a human-readable status message
func (lc *LoadbalancingController) getStatusMessage(status types.LoadbalancingStatus) string {
	switch status {
	case types.LoadbalancingStatusPending:
		return "Loadbalancing job is pending"
	case types.LoadbalancingStatusAnalyzing:
		return "Analyzing cluster state"
	case types.LoadbalancingStatusExecuting:
		return "Executing pod migrations"
	case types.LoadbalancingStatusCompleted:
		return "Loadbalancing completed successfully"
	case types.LoadbalancingStatusFailed:
		return "Loadbalancing failed"
	case types.LoadbalancingStatusCancelled:
		return "Loadbalancing cancelled"
	default:
		return "Unknown status"
	}
}
