package controller

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/gluesys"
	"ai-storage-orchestrator/pkg/preload"
	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ProvisioningController manages storage provisioning for AI/ML workloads
type ProvisioningController struct {
	k8sClient        K8sClientInterface
	gluesysClient    gluesys.Integration
	planStore        *StageExecutionPlanStore
	contextConfig    ContextPersistenceConfig
	provisionings    map[string]*ProvisioningJob
	provisioningsMux sync.RWMutex
	metrics          *types.ProvisioningMetrics

	// Storage profiles for different performance requirements
	storageProfiles map[string]types.StorageProfile

	// storageClassMap 는 정규 tier(NVME/HDD) → 실제 K8s StorageClass 매핑이다.
	// WHY: 기존 하드코딩 switch(tierToStorageClass) 를 ConfigMap(config.yaml provisioning
	//      섹션) 기반으로 대체하기 위한 필드. SC 명명 변경 시 재빌드 없이 ConfigMap 만 수정.
	storageClassMap map[string]string
	// defaultStorageClass 는 tier 를 정하지 못했을 때 쓰는 설정 기본 SC 다.
	defaultStorageClass string

	// v2.13 item 7: 효과 판정기(nil 이면 막힌 파드 판정 불가 — UNKNOWN + 사유로 기록).
	effectJudge ProvisioningEffectJudge
	// v2.13 bundle 1: DEGRADED 판정 뒤 이 작업이 만든 claim 을 지우는지(PROVISIONING_ROLLBACK_ENABLED, 기본 꺼짐).
	rollbackEnabled bool
	// v2.13 bundle 1: 워크로드 스토리지 판정기(workload_storage_effect.go). 롤백 스위치가 켜졌을 때만 쓴다.
	storageJudge WorkloadStorageEffectJudge
}

// SetWorkloadStorageEffectJudge 는 워크로드 스토리지 판정기(trace 스냅샷 storage_wait_ratio)를 연결한다.
func (pc *ProvisioningController) SetWorkloadStorageEffectJudge(j WorkloadStorageEffectJudge) {
	pc.provisioningsMux.Lock()
	pc.storageJudge = j
	pc.provisioningsMux.Unlock()
}

// judgeProvisioningWorkloadStorage 는 롤백 스위치가 켜져 있고 판정기가 있으면, claim Bound(actedAt) 전후 워크로드 trace 의
// storage_wait_ratio 를 보고서 규칙으로 판정해 eff 에 합친다. 막혀 있던 파드는 Bound 전 스냅샷이 없으므로 trace 의 모든 파드를 쓴다.
// 스위치 꺼짐이면 아무것도 안 한다.
func (pc *ProvisioningController) judgeProvisioningWorkloadStorage(job *ProvisioningJob, eff *types.OperatorEffectV1, actedAt time.Time) {
	pc.provisioningsMux.RLock()
	on, judge := pc.rollbackEnabled, pc.storageJudge
	pc.provisioningsMux.RUnlock()
	if !on || judge == nil {
		return
	}
	se := judge.JudgeWorkloadStorage(job.ctx, WorkloadStorageEffectInput{Operator: "provisioning", TraceID: eff.TraceID, ActedAt: actedAt})
	applyWorkloadStorageEffect(eff, se)
}

// SetRollbackEnabled 는 DEGRADED 판정 뒤 롤백 스위치다(PROVISIONING_ROLLBACK_ENABLED).
func (pc *ProvisioningController) SetRollbackEnabled(on bool) {
	pc.provisioningsMux.Lock()
	pc.rollbackEnabled = on
	pc.provisioningsMux.Unlock()
}

// decideProvisioningRollback 은 판정에 롤백 여부를 기록하고, DEGRADED + 스위치 켜짐이면 이 작업이 만든 claim 을
// 참조하는 파드가 없을 때만 지운다(이전 상태 = claim 없음). 쓰는 파드가 있거나 확인할 수 없으면 skipped + 사유.
// blocked_workload_unblocked 판정 자체는 DEGRADED 를 내지 않고, 스위치가 켜졌을 때 덧붙는 워크로드 스토리지 판정
// (judgeProvisioningWorkloadStorage)이 낸다.
func (pc *ProvisioningController) decideProvisioningRollback(job *ProvisioningJob, eff *types.OperatorEffectV1) {
	pc.provisioningsMux.RLock()
	on, ns, claim := pc.rollbackEnabled, job.Request.WorkloadNamespace, job.Details.PVCName
	pc.provisioningsMux.RUnlock()
	if !beginRollback(eff, on, ProvisioningRollbackSwitch) {
		return
	}
	users, _ := pc.k8sClient.(ClaimUsersReader)
	deleteUnusedClaim(eff, users, ns, claim, "claim", func(ctx context.Context) error {
		return pc.k8sClient.DeletePVC(ctx, ns, claim)
	})
}

// ProvisioningEffectInput 은 프로비저닝 효과 판정 입력이다(ActedAt = PVC Bound 확인 시각).
type ProvisioningEffectInput struct {
	Namespace, PodName, ClaimName string
	Before                        types.OperatorEffectSample
	ActedAt                       time.Time
}

// ProvisioningEffectJudge 는 프로비저닝 효과(막힌 워크로드 파드가 풀렸는지)를 실측으로 판정한다(operatorfacade.ProvisioningEffect).
type ProvisioningEffectJudge interface {
	// CaptureBlocked 는 PVC 생성 직전 워크로드 파드 스케줄 여부(0/1)와 trace id(없으면 "-")다.
	CaptureBlocked(ctx context.Context, namespace, pod, claim string) (types.OperatorEffectSample, string)
	// JudgeProvisioning 은 PVC Bound 뒤 판정 구간을 기다려 효과를 돌려준다(블로킹).
	JudgeProvisioning(ctx context.Context, in ProvisioningEffectInput) types.OperatorEffectV1
}

// SetProvisioningEffectJudge 는 효과 판정기를 연결한다.
func (pc *ProvisioningController) SetProvisioningEffectJudge(j ProvisioningEffectJudge) {
	pc.provisioningsMux.Lock()
	pc.effectJudge = j
	pc.provisioningsMux.Unlock()
}

// ProvisioningJob represents an active provisioning job
type ProvisioningJob struct {
	ID        string
	Request   *types.ProvisioningRequest
	Status    types.ProvisioningStatus
	Details   *types.ProvisioningDetails
	Context   *types.ContextEnvelopeV1
	CreatedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
}

// NewProvisioningController creates a new provisioning controller.
// gluesysClient can be nil; in that case Gluesys integration is disabled.
//
// provCfg 는 tier→StorageClass 매핑 설정이다. nil 이거나 일부 키만 채워져 있어도
// 빌트인 기본값(storage-nvme/storage-hdd) 위에 병합되므로 항상 안전한 매핑이 만들어진다.
func NewProvisioningController(k8sClient K8sClientInterface, gluesysClient gluesys.Integration, planStore *StageExecutionPlanStore, provCfg *config.ProvisioningConfig, contextConfig ...ContextPersistenceConfig) *ProvisioningController {
	// nil 또는 부분 매핑이면 빌트인 기본값으로 보정한다(self-protecting).
	// WHY: ConfigMap 이 optional 이라 호출자가 nil 을 넘길 수 있고, YAML 이 일부 tier 만
	//      정의할 수도 있다. 기본값 위에 덮어써 어떤 입력이든 2개 tier 가 항상 채워지게 한다.
	cfg := config.DefaultProvisioningConfig()
	if provCfg != nil {
		if strings.TrimSpace(provCfg.DefaultStorageClass) != "" {
			cfg.DefaultStorageClass = provCfg.DefaultStorageClass
		}
		config.MergeTierStorageClasses(cfg.TierStorageClasses, provCfg.TierStorageClasses)
		cfg.DefaultStorageClass = config.CanonicalDefaultStorageClass(cfg.DefaultStorageClass, cfg.TierStorageClasses)
	}

	persistence := ContextPersistenceConfig{}
	if len(contextConfig) > 0 {
		persistence = contextConfig[0]
	}
	pc := &ProvisioningController{
		k8sClient:     k8sClient,
		gluesysClient: gluesysClient,
		planStore:     planStore,
		contextConfig: persistence,
		provisionings: make(map[string]*ProvisioningJob),
		metrics: &types.ProvisioningMetrics{
			TotalProvisionings:      0,
			ActiveProvisionings:     0,
			TotalStorageProvisioned: "0Gi",
			AverageProvisionTime:    0,
		},
		storageProfiles:     make(map[string]types.StorageProfile),
		storageClassMap:     cfg.TierStorageClasses,
		defaultStorageClass: cfg.DefaultStorageClass,
	}

	// Initialize storage profiles
	pc.initializeStorageProfiles()

	return pc
}

// normalizeTier는 외부에서 들어온 tier 이름을 2티어 정규 값 NVME/HDD 로 정규화한다
// (v2.10 2티어 계약: L1·L2·storage-l1/l2·burst/cache/performance/nvme/ssd/... → NVME,
// L3·S3·storage-l3/s3·capacity/archive/hdd/cold → HDD). 인식 실패 시 빈 문자열.
func normalizeTier(tier string) string {
	return config.NormalizeTier(tier)
}

// tierToStorageClass는 정책에서 사용하는 tier 이름을 실제 클러스터 K8s StorageClass 이름으로
// 매핑한다. 매핑은 ConfigMap(config.yaml provisioning.tier_storage_classes)에서 주입되며,
// 부재 시 빌트인 기본값(storage-nvme/storage-hdd)을 사용한다.
//
// WHY: orchestrator validateRequest 가 tier 화이트리스트로 검증하더라도, PVC 의
//
//	storageClassName 은 클러스터에 실제로 존재하는 SC 이름이어야 Bound 가 된다.
//	정책 레이어(tier)와 K8s 레이어(SC name)를 분리하고, 그 매핑을 코드가 아닌 설정으로 빼서
//	SC 명명이 바뀌어도 재빌드 없이 ConfigMap 만 고치면 되게 한다. 레거시 L1~S3·별칭 입력은
//	normalizeTier 로 NVME/HDD 로 정규화된다.
//	알 수 없는 tier 면 빈 문자열을 반환하고, 호출 측에서 defaultStorageClass 로 보정한다.
func (pc *ProvisioningController) tierToStorageClass(tier string) string {
	if sc, ok := pc.storageClassMap[normalizeTier(tier)]; ok {
		return sc
	}
	return ""
}

// tierForStorageClass 는 SC 이름으로부터 tier 를 역추론한다.
// WHY: 알 수 없는 tier 를 default SC 로 보정할 때, 응답/라벨의 ActualClass 가 그 SC 와
//
//	일관된 tier 를 갖도록 한다. 매핑에 없으면 판정 불가("")이며 HDD 로 떨어뜨리지 않는다.
func (pc *ProvisioningController) tierForStorageClass(sc string) string {
	for tier, name := range pc.storageClassMap {
		if name == sc {
			return tier
		}
	}
	// 레거시 SC 이름(storage-l1 등, 기존 PVC)은 2티어 정규화로 읽는다.
	return normalizeTier(sc)
}

// initializeStorageProfiles sets up the tier whitelist (description only).
// WHY: tier 화이트리스트는 v2.10 2티어 계약의 NVME/HDD 2종으로만 운용한다.
//
//	(레거시 L1~S3·burst/performance/capacity/archive 는 호환 입력으로만 받아 NVME/HDD 로 읽는다.)
//	v2.13 item 7: 4티어 시절 추정 수치(read/write MB/s·IOPS)는 측정값이 아니므로 지웠다 — 응답에 성능 수치를 싣지 않는다.
func (pc *ProvisioningController) initializeStorageProfiles() {
	pc.storageProfiles[config.TierNVME] = types.StorageProfile{
		Name:        config.TierNVME,
		Description: "NVME tier → storage-nvme (Tier1/nvmepool: 반복 참조·랜덤 읽기·버스트 쓰기, hot-data)",
	}

	pc.storageProfiles[config.TierHDD] = types.StorageProfile{
		Name:        config.TierHDD,
		Description: "HDD tier → storage-hdd (Tier2/coldpool: 순차 대용량·샤드 출력·장기 미참조)",
	}
}

// CreateProvisioning creates a new storage provisioning for AI/ML workload
func (pc *ProvisioningController) CreateProvisioning(req *types.ProvisioningRequest) (*types.ProvisioningResponse, error) {
	// Validate request
	if err := pc.validateRequest(req); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	contextEnvelope, err := pc.saveExecutionContext(req)
	if err != nil {
		return nil, err
	}
	pc.saveStageExecutionPlanForProvisioning(req, contextEnvelope)

	// Generate unique provisioning ID
	provisioningID := fmt.Sprintf("provisioning-%s", uuid.New().String()[:8])

	// Select appropriate storage class if not specified
	if req.StorageClass == "" {
		req.StorageClass = pc.selectStorageClass(req)
	}

	// Set default access mode if not specified
	if req.AccessMode == "" {
		req.AccessMode = "ReadWriteOnce"
	}

	// Create provisioning job
	pvcName := strings.TrimSpace(req.PVCName)
	if pvcName == "" {
		pvcName = fmt.Sprintf("pvc-%s-%s", req.WorkloadName, provisioningID[:8])
	}
	blocked := ""
	if req.BlockedPod != "" {
		blocked = req.WorkloadNamespace + "/" + req.BlockedPod
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &ProvisioningJob{
		ID:      provisioningID,
		Request: req,
		Status:  types.ProvisioningStatusPending,
		Details: &types.ProvisioningDetails{
			CreatedAt:   time.Now(),
			PVCName:     pvcName,
			ActualSize:  req.StorageSize,
			ActualClass: req.StorageClass,
			BlockedPod:  blocked,
			EffectState: types.EffectStateNoneRecorded,
		},
		Context:   contextEnvelope,
		CreatedAt: time.Now(),
		ctx:       ctx,
		cancel:    cancel,
	}

	// Store job
	pc.provisioningsMux.Lock()
	pc.provisionings[provisioningID] = job
	pc.metrics.TotalProvisionings++
	pc.metrics.ActiveProvisionings++
	pc.provisioningsMux.Unlock()

	// 실행 goroutine이 job.Status/Details를 갱신하므로, 시작 전에 응답 스냅샷을 만든다(data race 방지).
	response := &types.ProvisioningResponse{
		ProvisioningID:  provisioningID,
		Status:          job.Status,
		Message:         "Provisioning request accepted and processing",
		Details:         cloneProvisioningDetails(job.Details),
		ContextID:       contextID(contextEnvelope),
		ContextRevision: contextRevision(contextEnvelope),
	}

	// Start provisioning asynchronously
	go pc.executeProvisioning(job)

	log.Printf("Provisioning %s: Created for workload %s/%s with size %s, class %s",
		provisioningID, req.WorkloadNamespace, req.WorkloadName, req.StorageSize, req.StorageClass)

	return response, nil
}

func (pc *ProvisioningController) saveStageExecutionPlanForProvisioning(req *types.ProvisioningRequest, contextEnvelope *types.ContextEnvelopeV1) {
	if pc == nil || pc.planStore == nil || req == nil {
		return
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.Annotations["run_id"])
	}
	if runID == "" {
		runID = strings.TrimSpace(req.WorkloadName)
	}
	targetStage := strings.TrimSpace(req.TargetStage)
	if targetStage == "" {
		targetStage = strings.TrimSpace(req.Annotations["target_stage"])
	}
	if targetStage == "" {
		targetStage = "storage"
	}
	namespace := strings.TrimSpace(req.WorkloadNamespace)
	policyAnnotations := map[string]string{
		"ai-storage/policy-name":   req.Annotations["policy_name"],
		"ai-storage/policy-action": req.Annotations["policy_action"],
	}
	storageAnnotations := map[string]string{
		"ai-storage/storage-class": req.StorageClass,
		"ai-storage/workload-type": req.WorkloadType,
	}
	for key, value := range req.Annotations {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			continue
		}
		storageAnnotations[key] = value
	}
	pc.planStore.Save(&types.StageExecutionPlan{
		Namespace:          namespace,
		RunID:              runID,
		TargetStage:        targetStage,
		Kind:               "provisioning",
		ResourceRequests:   map[string]string{},
		SchedulerName:      "ai-storage-scheduler",
		NodeSelector:       cloneStringMap(req.Labels),
		QueueLabel:         targetStage,
		StorageAnnotations: storageAnnotations,
		PolicyAnnotations:  policyAnnotations,
		ContextID:          contextID(contextEnvelope),
		ContextRevision:    contextRevision(contextEnvelope),
	})
}

func (pc *ProvisioningController) saveExecutionContext(req *types.ProvisioningRequest) (*types.ContextEnvelopeV1, error) {
	if pc == nil || req == nil || !pc.contextConfig.Enabled {
		return nil, nil
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.Annotations["run_id"])
	}
	if runID == "" {
		runID = strings.TrimSpace(req.WorkloadName)
	}
	stageID := strings.TrimSpace(req.TargetStage)
	if stageID == "" {
		stageID = strings.TrimSpace(req.Annotations["target_stage"])
	}
	if stageID == "" {
		stageID = "storage"
	}
	return persistExecutionContext(context.Background(), pc.contextConfig, req.Context, strings.TrimSpace(req.WorkloadNamespace), runID, stageID)
}

// selectedTierLabel·selectedTierAnnotation 은 웹훅·스케줄러가 읽는 플랫폼 공통 티어 키다(v2.12: 라벨 키를
// 애노테이션 키로 잘못 쓰던 것을 바로잡음 — 웹훅·스케줄러는 라벨 ai-storage-selected-tier 를 읽는다).
const (
	selectedTierLabel      = "ai-storage-selected-tier"
	selectedTierAnnotation = "ai-storage/selected-tier"
)

// provisioningPVCMetadata 는 프로비저닝 PVC 의 라벨·애노테이션이다. 티어 판정 불가("")면 티어 키를 쓰지 않는다.
func provisioningPVCMetadata(job *ProvisioningJob, tier, scName string) (map[string]string, map[string]string) {
	pvcLabels := map[string]string{
		"app":             "ai-storage-orchestrator",
		"component":       "provisioning",
		"provisioning-id": job.ID,
		"workload-name":   job.Request.WorkloadName,
		"workload-type":   job.Request.WorkloadType,
	}
	// WHY: tier 결정 결과를 annotation 으로도 남겨 Pod/PVC 검사 시 별도 도구에서 동일 값을 읽어갈 수 있게 한다.
	pvcAnnotations := map[string]string{
		"ai-storage/storage-class":   scName,
		"ai-storage/provisioning-id": job.ID,
	}
	if tier != "" {
		pvcLabels[selectedTierLabel] = tier
		pvcAnnotations[selectedTierAnnotation] = tier
		pvcAnnotations["storage.keti.io/tier-hint"] = tier
	}
	return pvcLabels, pvcAnnotations
}

// executeProvisioning creates the actual PVC via Kubernetes API and waits for it to be Bound.
func (pc *ProvisioningController) executeProvisioning(job *ProvisioningJob) {
	startTime := time.Now()
	pc.updateJobStatus(job, types.ProvisioningStatusCreating)
	// 사전 적재는 모드가 비어 있으면 반환만 한다. gluesys 는 복사를 호출하지 않는다.
	if job.Request != nil && job.Details != nil {
		if status, err := preload.FromAnnotations(os.Getenv(preload.EnvMode), job.Request.WorkloadName, job.Request.WorkloadNamespace, job.Details.PVCName, job.Request.Annotations, nil); status != "" || err != nil {
			log.Printf("Provisioning %s: preload %s %v", job.ID, status, err)
		}
	}

	// v2.13 item 7: 막힌 워크로드 파드가 있으면 PVC 를 만들기 직전 그 파드 상태(Pending 인지)를 실측한다.
	pc.provisioningsMux.RLock()
	judge := pc.effectJudge
	pc.provisioningsMux.RUnlock()
	before, trace := types.OperatorEffectSample{UnavailableReason: "no blocked workload pod in the request"}, "-"
	if job.Request.BlockedPod != "" {
		before.UnavailableReason = "provisioning effect judge (pod reader) is not configured"
		if judge != nil {
			cctx, cancel := context.WithTimeout(job.ctx, 30*time.Second)
			before, trace = judge.CaptureBlocked(cctx, job.Request.WorkloadNamespace, job.Request.BlockedPod, job.Details.PVCName)
			cancel()
		}
	}

	// tier 이름을 실제 K8s StorageClass 이름으로 변환한다.
	// WHY: PVC.spec.storageClassName 은 클러스터에 실제 존재하는 SC 이름이어야 Bound 가
	//      된다. 정책/API 레이어에서는 tier 이름(NVME/HDD)으로 통일해 사용하고,
	//      K8s 생성 시점에만 변환한다. 레거시 L1~S3·별칭 입력은 normalize 후 동일한 변환 경로를 탄다.
	tier := normalizeTier(job.Details.ActualClass)
	scName := pc.tierToStorageClass(tier)
	if scName == "" {
		// 안전망: 알 수 없는 tier 면 config 의 default_storage_class 로 보정한다.
		// WHY: 클러스터에 없는 SC 면 PVC 가 영구 Pending 되므로 항상 존재하는 기본 SC 로
		//      떨어뜨린다. 기존엔 tier="S3" 고정이었으나 이제 설정값(defaultStorageClass)을 따른다.
		//      SC 가 매핑에 없으면 tier 는 판정 불가("")로 두고 라벨에 쓰지 않는다.
		log.Printf("Provisioning %s: WARN unknown tier %q, falling back to default SC %q",
			job.ID, job.Details.ActualClass, pc.defaultStorageClass)
		scName = pc.defaultStorageClass
		// ActualClass 라벨이 보정된 SC 와 일관되도록 tier 도 역추론한다.
		tier = pc.tierForStorageClass(scName)
	}
	// ActualClass 도 정규 NVME/HDD 로 정규화해 두어 외부 응답이 일관되도록 한다(GET 과 경합하지 않게 잠금 안에서).
	pc.provisioningsMux.Lock()
	job.Details.ActualClass = tier
	pc.provisioningsMux.Unlock()

	log.Printf("Provisioning %s: Creating PVC %s (size=%s, tier=%s, sc=%s, access=%s) in namespace %s",
		job.ID, job.Details.PVCName, job.Details.ActualSize,
		tier, scName, job.Request.AccessMode, job.Request.WorkloadNamespace)

	pvcLabels, pvcAnnotations := provisioningPVCMetadata(job, tier, scName)

	err := pc.k8sClient.CreatePVCWithAnnotations(
		job.ctx,
		job.Request.WorkloadNamespace,
		job.Details.PVCName,
		job.Details.ActualSize,
		scName,
		job.Request.AccessMode,
		pvcLabels,
		pvcAnnotations,
	)
	if err != nil {
		log.Printf("Provisioning %s: PVC creation failed: %v", job.ID, err)
		pc.failProvisioning(job, trace, fmt.Sprintf("PVC %s/%s creation failed: %v", job.Request.WorkloadNamespace, job.Details.PVCName, err))
		return
	}

	// WaitForFirstConsumer 모드 SC 의 PVC 는 consumer Pod 없이는 Pending 으로 머무른다.
	// binder Pod 을 짧게 띄워 binding 을 유도한 뒤 정리한다.
	binderPod := fmt.Sprintf("pvc-binder-%s", strings.ToLower(job.ID))
	if len(binderPod) > 50 {
		binderPod = binderPod[:50]
	}
	if bindErr := pc.k8sClient.CreateBindingPodForPVC(job.ctx, job.Request.WorkloadNamespace, job.Details.PVCName, binderPod); bindErr != nil {
		log.Printf("Provisioning %s: WARN binder pod create failed: %v (PVC may stay Pending if SC=WaitForFirstConsumer)", job.ID, bindErr)
	} else {
		log.Printf("Provisioning %s: binder pod %s/%s started for PVC %s", job.ID, job.Request.WorkloadNamespace, binderPod, job.Details.PVCName)
		defer func() {
			_ = pc.k8sClient.DeletePod(context.Background(), job.Request.WorkloadNamespace, binderPod)
		}()
	}

	// Wait up to 5 minutes for the PVC to be Bound by the storage provisioner
	if err := pc.k8sClient.WaitForPVCReady(job.ctx, job.Request.WorkloadNamespace, job.Details.PVCName, 300); err != nil {
		log.Printf("Provisioning %s: PVC did not become Bound: %v", job.ID, err)
		pc.failProvisioning(job, trace, fmt.Sprintf("PVC %s/%s did not become Bound: %v", job.Request.WorkloadNamespace, job.Details.PVCName, err))
		return
	}

	readyTime := time.Now()
	pc.provisioningsMux.Lock()
	job.Status = types.ProvisioningStatusReady
	job.Details.ReadyAt = &readyTime
	job.Details.UpdatedAt = &readyTime
	if job.Request.BlockedPod != "" {
		job.Details.EffectState = types.EffectStatePending
	}
	pc.provisioningsMux.Unlock()

	provisionTime := time.Since(startTime).Seconds()
	pc.provisioningsMux.Lock()
	if pc.metrics.AverageProvisionTime == 0 {
		pc.metrics.AverageProvisionTime = provisionTime
	} else {
		pc.metrics.AverageProvisionTime = (pc.metrics.AverageProvisionTime + provisionTime) / 2
	}
	pc.metrics.ActiveProvisionings--
	pc.provisioningsMux.Unlock()

	log.Printf("Provisioning %s: PVC %s is Bound and ready (%.2fs)", job.ID, job.Details.PVCName, provisionTime)

	// Best-effort hint to Gluesys that this dataset/PVC will be used.
	log.Printf("[KETI->storage-backend] Requesting PrepareDataset hint (outcome logged by the storage backend adapter) for provisioning job %s dataset=%s", job.ID, job.Details.PVCName)
	pc.notifyMantaPrepareDataset(job)

	if job.Request.BlockedPod == "" {
		eff := types.OperatorEffectV1{Operator: "provisioning", Effect: types.EffectUnknown, Basis: provisioningEffectBasis,
			Verification: types.VerificationUnverified, Reason: "no blocked workload pod in the request; claim Bound, unblocking effect not judged"}
		log.Printf("trace_id=%s [P6] %s", orDash(trace), eff.P6Line("bound", pc.p6Extra(job)))
		return
	}
	pc.judgeProvisioningEffect(job, judge, ProvisioningEffectInput{Namespace: job.Request.WorkloadNamespace, PodName: job.Request.BlockedPod,
		ClaimName: job.Details.PVCName, Before: before, ActedAt: readyTime}, trace)
}

// provisioningEffectBasis 는 operatorfacade.ProvisioningEffectBasis 와 같다(controller 는 facade 를 import 하지 않는다).
const provisioningEffectBasis = "blocked_workload_unblocked"

// failProvisioning 은 실패를 기록하고 [P6] 줄(UNKNOWN + 사유)을 남긴다 — Bound 된 claim 이 없으니 효과는 판정하지 않는다.
func (pc *ProvisioningController) failProvisioning(job *ProvisioningJob, trace, reason string) {
	pc.provisioningsMux.Lock()
	job.Status = types.ProvisioningStatusFailed
	now := time.Now()
	job.Details.UpdatedAt = &now
	job.Details.FailureReason = reason
	job.Details.EffectState = types.EffectStateNoneRecorded
	pc.metrics.ActiveProvisionings--
	pc.provisioningsMux.Unlock()
	eff := types.OperatorEffectV1{Operator: "provisioning", Effect: types.EffectUnknown, Basis: provisioningEffectBasis,
		Verification: types.VerificationUnverified, Reason: reason + "; effect not judged"}
	log.Printf("trace_id=%s [P6] %s", orDash(trace), eff.P6Line("failed", pc.p6Extra(job)))
}

func (pc *ProvisioningController) p6Extra(job *ProvisioningJob) string {
	pc.provisioningsMux.RLock()
	defer pc.provisioningsMux.RUnlock()
	blocked := job.Details.BlockedPod
	if blocked == "" {
		blocked = "-"
	}
	return fmt.Sprintf("claim=%s/%s blocked_pod=%s size=%s access_mode=%s tier=%s provisioning=%s", job.Request.WorkloadNamespace,
		job.Details.PVCName, blocked, orDash(job.Details.ActualSize), orDash(job.Request.AccessMode), orDash(job.Details.ActualClass), job.ID)
}

// judgeProvisioningEffect 는 PVC Bound 뒤 효과를 판정해 GET 상태에 노출하고 [P6] provisioning 줄을 남긴다.
func (pc *ProvisioningController) judgeProvisioningEffect(job *ProvisioningJob, judge ProvisioningEffectJudge, in ProvisioningEffectInput, trace string) {
	var eff types.OperatorEffectV1
	if judge == nil {
		now := time.Now()
		b := in.Before
		eff = types.OperatorEffectV1{Operator: "provisioning", Effect: types.EffectUnknown, Basis: provisioningEffectBasis, Before: &b,
			Verification: types.VerificationUnverified, Reason: "provisioning effect judge (pod reader) is not configured", ActedAt: &in.ActedAt, JudgedAt: &now}
	} else {
		eff = judge.JudgeProvisioning(job.ctx, in)
	}
	if eff.TraceID == "" || eff.TraceID == "-" {
		eff.TraceID = orDash(trace)
	}
	pc.judgeProvisioningWorkloadStorage(job, &eff, in.ActedAt)
	pc.decideProvisioningRollback(job, &eff)
	pc.provisioningsMux.Lock()
	job.Details.Effect = &eff
	job.Details.EffectState = types.EffectStateJudged
	now := time.Now()
	job.Details.UpdatedAt = &now
	pc.provisioningsMux.Unlock()
	log.Printf("trace_id=%s [P6] %s", eff.TraceID, eff.P6Line("bound", pc.p6Extra(job)))
}

// updateJobStatus updates the status of a provisioning job
func (pc *ProvisioningController) updateJobStatus(job *ProvisioningJob, status types.ProvisioningStatus) {
	pc.provisioningsMux.Lock()
	defer pc.provisioningsMux.Unlock()

	job.Status = status
	now := time.Now()
	job.Details.UpdatedAt = &now
}

// selectStorageClass selects appropriate storage class based on requirements.
// WHY: 반환값은 정책 레이어의 tier 이름(NVME/HDD) 이고,
//
//	실제 K8s SC 이름으로의 변환은 tierToStorageClass 가 담당한다.
//	모르는 워크로드 유형은 HDD 로 떨어뜨리지 않고 설정 기본 SC(default_storage_class)의 tier 를 쓴다.
func (pc *ProvisioningController) selectStorageClass(req *types.ProvisioningRequest) string {
	// If performance requirements are specified, select based on them
	if req.RequiredReadThroughput > 0 || req.RequiredWriteThroughput > 0 || req.RequiredIOPS > 0 {
		// High throughput / IOPS → NVME
		if req.RequiredReadThroughput >= 600 || req.RequiredWriteThroughput >= 300 {
			return config.TierNVME
		}
		if req.RequiredIOPS >= 8000 {
			return config.TierNVME
		}

		// Balanced requirements → HDD (capacity)
		return config.TierHDD
	}

	// Select based on workload type
	switch req.WorkloadType {
	case "training":
		// Training workloads → NVME (low latency)
		return config.TierNVME
	case "inference":
		// Inference → HDD (capacity, balanced)
		return config.TierHDD
	case "data-pipeline":
		// Data pipelines benefit from burst I/O → NVME
		return config.TierNVME
	default:
		tier := pc.tierForStorageClass(pc.defaultStorageClass)
		log.Printf("Provisioning: workload type %q에 대한 tier 규칙 없음 → 설정 기본 SC %q의 tier %q 사용",
			req.WorkloadType, pc.defaultStorageClass, tier)
		return tier
	}
}

// EnsureStandardPVCsForWorkload 는 Gluesys 스토리지 표준에 따라
// 특정 워크로드(namespace/name, type)에 필요한 PVC들을 생성/보장한다.
// 이미 동일 PVC가 provisioning map 에 존재하면 재생성하지 않는다.
func (pc *ProvisioningController) EnsureStandardPVCsForWorkload(workloadNamespace, workloadName string, workloadType types.WorkloadType, needOutput, needCache bool) error {
	policy := types.GetStoragePolicy(workloadType, needOutput, needCache)
	if len(policy) == 0 {
		log.Printf("[StoragePolicy] workload=%s/%s type=%s -> no PVC required", workloadNamespace, workloadName, workloadType)
		return nil
	}

	log.Printf("[StoragePolicy] workload=%s/%s type=%s -> %d PVC required", workloadNamespace, workloadName, workloadType, len(policy))

	for _, req := range policy {
		pvcName := types.BuildPVCName(workloadName, req.Role)

		// 이미 생성된 PVC/provisioning 이 있는지 확인
		if pc.hasProvisioningForPVC(workloadNamespace, pvcName) {
			log.Printf("[Provisioning] PVC %s/%s already ensured (role=%s, class=%s)", workloadNamespace, pvcName, req.Role, req.StorageClass)
			continue
		}

		// ProvisioningRequest 생성 (auto_size=true, StorageClass는 정책에서 지정)
		provReq := &types.ProvisioningRequest{
			WorkloadName:      workloadName,
			WorkloadNamespace: workloadNamespace,
			WorkloadType:      string(workloadType),
			// v2.13 item 7: 크기를 지어내지 않는다 — 표준 정책에는 선언된 크기가 없으므로 이 요청은 storage_size 없음으로 거부된다.
			StorageClass: req.StorageClass,
			MountPath:    req.MountPath,
		}

		resp, err := pc.CreateProvisioning(provReq)
		if err != nil {
			log.Printf("[Provisioning] failed to ensure PVC %s/%s (role=%s, class=%s): %v", workloadNamespace, pvcName, req.Role, req.StorageClass, err)
			return err
		}

		log.Printf("[Provisioning] ensured PVC %s/%s via provisioning_id=%s (role=%s, class=%s, mount=%s)",
			workloadNamespace, resp.Details.PVCName, resp.ProvisioningID, req.Role, req.StorageClass, req.MountPath)
	}

	return nil
}

// hasProvisioningForPVC 는 동일 네임스페이스/워크로드에 대해 이미 PVC가 존재하는지를
// ProvisioningController 내부 상태를 기준으로 확인한다.
func (pc *ProvisioningController) hasProvisioningForPVC(namespace, pvcName string) bool {
	pc.provisioningsMux.RLock()
	defer pc.provisioningsMux.RUnlock()

	for _, job := range pc.provisionings {
		if job == nil || job.Details == nil || job.Request == nil {
			continue
		}
		if job.Details.PVCName == pvcName && job.Request.WorkloadNamespace == namespace {
			return true
		}
	}
	return false
}

// buildPVCName 는 워크로드 이름과 역할( input / output / cache )에 따라 사람이 이해하기 쉬운 PVC 이름을 만든다.
// 예: training-job -> training-job-input, training-job-output, training-job-cache
// PVC 이름 생성 로직은 types.BuildPVCName 으로 이동했다.

// cloneProvisioningDetails returns a deep copy of d so callers outside the lock
// cannot race with executeProvisioning which mutates scalar fields and the
// MountedPods slice under provisioningsMux.Lock.
func cloneProvisioningDetails(d *types.ProvisioningDetails) *types.ProvisioningDetails {
	if d == nil {
		return nil
	}
	c := *d // shallow copy of scalar fields
	if d.UpdatedAt != nil {
		t := *d.UpdatedAt
		c.UpdatedAt = &t
	}
	if d.ReadyAt != nil {
		t := *d.ReadyAt
		c.ReadyAt = &t
	}
	// MountedPods is a []string slice — copy so the caller owns the backing array.
	if d.MountedPods != nil {
		c.MountedPods = make([]string, len(d.MountedPods))
		copy(c.MountedPods, d.MountedPods)
	}
	c.Effect = d.Effect.Clone()
	return &c
}

// GetProvisioning retrieves the status of a provisioning job
func (pc *ProvisioningController) GetProvisioning(provisioningID string) (*types.ProvisioningResponse, error) {
	pc.provisioningsMux.RLock()
	job, exists := pc.provisionings[provisioningID]
	var details *types.ProvisioningDetails
	var status types.ProvisioningStatus
	var id string
	var contextEnvelope *types.ContextEnvelopeV1
	if exists {
		details = cloneProvisioningDetails(job.Details)
		status = job.Status
		id = job.ID
		contextEnvelope = job.Context
	}
	pc.provisioningsMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("provisioning %s not found", provisioningID)
	}

	return &types.ProvisioningResponse{
		ProvisioningID:  id,
		Status:          status,
		Message:         pc.getStatusMessage(status),
		Details:         details,
		ContextID:       contextID(contextEnvelope),
		ContextRevision: contextRevision(contextEnvelope),
	}, nil
}

// ListProvisionings returns all provisioning jobs
func (pc *ProvisioningController) ListProvisionings() []*types.ProvisioningResponse {
	pc.provisioningsMux.RLock()
	defer pc.provisioningsMux.RUnlock()

	result := make([]*types.ProvisioningResponse, 0, len(pc.provisionings))
	for _, job := range pc.provisionings {
		result = append(result, &types.ProvisioningResponse{
			ProvisioningID:  job.ID,
			Status:          job.Status,
			Message:         pc.getStatusMessage(job.Status),
			Details:         cloneProvisioningDetails(job.Details),
			ContextID:       contextID(job.Context),
			ContextRevision: contextRevision(job.Context),
		})
	}

	return result
}

// DeleteProvisioning deletes a provisioning job and its resources
func (pc *ProvisioningController) DeleteProvisioning(provisioningID string) error {
	pc.provisioningsMux.Lock()
	job, exists := pc.provisionings[provisioningID]
	if !exists {
		pc.provisioningsMux.Unlock()
		return fmt.Errorf("provisioning %s not found", provisioningID)
	}

	// Best-effort hint to Gluesys before we delete the PVC.
	log.Printf("[KETI->storage-backend] Requesting ReleaseDataset hint (outcome logged by the storage backend adapter) dataset=%s", job.Details.PVCName)
	pc.notifyMantaReleaseDataset(job)

	// Cancel the job context (stops any in-flight WaitForPVCReady)
	job.cancel()
	pvcName := job.Details.PVCName
	namespace := job.Request.WorkloadNamespace

	job.Status = types.ProvisioningStatusDeleting
	pc.provisioningsMux.Unlock()

	log.Printf("Provisioning %s: Deleting PVC %s/%s", provisioningID, namespace, pvcName)

	// Use background context — job ctx is already cancelled above
	delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := pc.k8sClient.DeletePVC(delCtx, namespace, pvcName); err != nil {
		log.Printf("Provisioning %s: PVC deletion failed (continuing cleanup): %v", provisioningID, err)
	}

	pc.provisioningsMux.Lock()
	delete(pc.provisionings, provisioningID)
	pc.metrics.ActiveProvisionings--
	pc.provisioningsMux.Unlock()

	log.Printf("Provisioning %s: Deleted successfully", provisioningID)
	return nil
}

// buildDatasetContext builds DatasetContext for a provisioning job.
func (pc *ProvisioningController) buildDatasetContext(job *ProvisioningJob) gluesys.DatasetContext {
	if job == nil || job.Request == nil || job.Details == nil {
		return gluesys.DatasetContext{}
	}
	return gluesys.DatasetContext{
		WorkloadName: job.Request.WorkloadName,
		DatasetName:  job.Details.PVCName,
		Namespace:    job.Request.WorkloadNamespace,
		NodeName:     "",
		PVCName:      job.Details.PVCName,
		PVName:       "",
	}
}

// notifyGluesysPrepareDataset sends a best-effort PrepareDataset hint to Gluesys.
func (pc *ProvisioningController) notifyMantaPrepareDataset(job *ProvisioningJob) {
	if pc.gluesysClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dctx := pc.buildDatasetContext(job)
		if dctx.DatasetName == "" {
			return
		}
		if err := pc.gluesysClient.PrepareDataset(ctx, dctx); err != nil {
			log.Printf("gluesys PrepareDataset error (provisioning %s): %v", job.ID, err)
		}
	}()
}

// notifyGluesysReleaseDataset sends a best-effort ReleaseDatasetHint to Gluesys.
func (pc *ProvisioningController) notifyMantaReleaseDataset(job *ProvisioningJob) {
	if pc.gluesysClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dctx := pc.buildDatasetContext(job)
		if dctx.DatasetName == "" {
			return
		}
		if err := pc.gluesysClient.ReleaseDatasetHint(ctx, dctx); err != nil {
			log.Printf("gluesys ReleaseDatasetHint error (provisioning %s): %v", job.ID, err)
		}
	}()
}

// GetRecommendation provides storage recommendations for a workload
func (pc *ProvisioningController) GetRecommendation(workloadType string) *types.WorkloadStorageRecommendation {
	var recommendation types.WorkloadStorageRecommendation
	recommendation.WorkloadType = workloadType

	switch workloadType {
	case "training":
		recommendation.RecommendedClass = config.TierNVME
		recommendation.RecommendedProfile = pc.storageProfiles[config.TierNVME]
		recommendation.Reasoning = "AI training workloads need NVME for low-latency dataset streaming during training iterations"

	case "inference":
		recommendation.RecommendedClass = config.TierHDD
		recommendation.RecommendedProfile = pc.storageProfiles[config.TierHDD]
		recommendation.Reasoning = "Inference workloads need balanced HDD capacity for loading models and serving requests"

	case "data-pipeline":
		recommendation.RecommendedClass = config.TierNVME
		recommendation.RecommendedProfile = pc.storageProfiles[config.TierNVME]
		recommendation.Reasoning = "Data pipelines benefit from NVME for high-throughput intermediate I/O"

	default:
		// 모르는 유형은 HDD 로 떨어뜨리지 않는다: 추천 tier 판정 불가(사유 기록).
		recommendation.RecommendedClass = ""
		recommendation.Reasoning = fmt.Sprintf("판정 불가: workload type %q에 대한 tier 규칙 없음(프로비저닝 시 설정 기본 SC %q 사용)", workloadType, pc.defaultStorageClass)
	}

	// v2.13 item 7: 워크로드 유형만으로 정한 크기(500/100/250/200Gi)는 근거가 없어 추천하지 않는다.
	recommendation.RecommendedSize = ""
	recommendation.Reasoning += "; no size is recommended (no measured basis): declare storage_size from the workload's claim"
	return &recommendation
}

// GetMetrics returns provisioning metrics
func (pc *ProvisioningController) GetMetrics() *types.ProvisioningMetrics {
	pc.provisioningsMux.RLock()
	defer pc.provisioningsMux.RUnlock()

	// Return a shallow copy so the caller cannot race against background writers.
	// ProvisioningMetrics contains only scalar fields (int64, float64, string) —
	// a shallow struct copy is a true deep copy (no shared backing arrays/maps).
	m := *pc.metrics
	return &m
}

// validateRequest validates a provisioning request
func (pc *ProvisioningController) validateRequest(req *types.ProvisioningRequest) error {
	if req.WorkloadName == "" {
		return fmt.Errorf("workload_name is required")
	}
	if req.WorkloadNamespace == "" {
		return fmt.Errorf("workload_namespace is required")
	}
	if req.WorkloadType == "" {
		return fmt.Errorf("workload_type is required")
	}

	// v2.13 item 7: 크기는 선언된 값만 쓴다(auto_size 로 워크로드 유형별 크기를 지어내지 않는다).
	if strings.TrimSpace(req.StorageSize) == "" {
		if req.AutoSize {
			return fmt.Errorf("storage_size is required: auto_size no longer invents a size (no measured basis); declare the claim's requested size")
		}
		return fmt.Errorf("storage_size is required")
	}
	if _, err := resource.ParseQuantity(req.StorageSize); err != nil {
		return fmt.Errorf("invalid storage_size %q: %v", req.StorageSize, err)
	}
	if req.PVCName != "" {
		if errs := validation.IsDNS1123Subdomain(req.PVCName); len(errs) > 0 {
			return fmt.Errorf("invalid pvc_name %q: %s", req.PVCName, strings.Join(errs, "; "))
		}
	}
	if req.BlockedPod != "" && req.PVCName == "" {
		return fmt.Errorf("blocked_pod requires pvc_name (the claim the pod references)")
	}

	// Validate storage class if provided.
	// WHY: 2티어 계약의 정규 tier(NVME/HDD) 만 허용한다. 레거시 L1~S3·storage-l*·
	//      burst/performance/capacity/archive 입력은 호환을 위해 normalize 후 화이트리스트와 매칭한다.
	//      잘못된 tier 가 들어오면 PVC 의 storageClassName 이 클러스터에 없는 값이 되어
	//      영구 Pending 된다.
	if req.StorageClass != "" {
		normalized := normalizeTier(req.StorageClass)
		if normalized == "" {
			return fmt.Errorf("invalid storage_class: %s (valid tiers: NVME, HDD; legacy L1/L2/L3/S3·storage-l*·burst/cache/performance/capacity/archive 도 호환 입력으로 허용)", req.StorageClass)
		}
		if _, exists := pc.storageProfiles[normalized]; !exists {
			return fmt.Errorf("invalid storage_class: %s (no profile for tier %s)", req.StorageClass, normalized)
		}
		req.StorageClass = normalized // 이후 단계에서 일관된 NVME/HDD 사용
	}

	return nil
}

// getStatusMessage returns a human-readable status message
func (pc *ProvisioningController) getStatusMessage(status types.ProvisioningStatus) string {
	switch status {
	case types.ProvisioningStatusPending:
		return "Provisioning request is pending"
	case types.ProvisioningStatusCreating:
		return "Creating storage resources"
	case types.ProvisioningStatusReady:
		return "Storage is ready and available"
	case types.ProvisioningStatusFailed:
		return "Provisioning failed"
	case types.ProvisioningStatusDeleting:
		return "Deleting storage resources"
	default:
		return "Unknown status"
	}
}
