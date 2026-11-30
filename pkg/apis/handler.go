// Package apis는 오케스트레이터 HTTP API를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package apis

import (
	"ai-storage-orchestrator/pkg/operatorhistory"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"ai-storage-orchestrator/pkg/configapi"
	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/etri"
	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/metrics"
	nodestoragestate "ai-storage-orchestrator/pkg/nodestoragestate"
	"ai-storage-orchestrator/pkg/operatorfacade"
	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"

	"github.com/gin-gonic/gin"
)

// Handler provides HTTP API endpoints for the migration orchestrator
type Handler struct {
	operatorHistory         *operatorhistory.Store // nil = operatorhistory.Shared()
	migrationController     *controller.MigrationController
	autoscalingController   *controller.AutoscalingController
	loadbalancingController *controller.LoadbalancingController
	provisioningController  *controller.ProvisioningController
	preemptionController    *controller.PreemptionController
	cachingController       *controller.CachingController
	insightController       *controller.InsightController
	etriHTTPHandler         *etri.HTTPHandler
	actionFacade            *operatorfacade.Facade
	diagnosisService        *controller.DiagnosisService
	snapshotRepo            SnapshotRepository
	snapshotEnricher        SnapshotEnricher
	tierReader              tier.Reader
	tierWriter              tier.Writer
	tierHistory             TierHistoryLister
	inefficiencyRules       *metrics.InefficiencyRules
	matchPreview            MatchPreviewFunc
	// v2.13.6: 이동 전 마운트 확인(확인 파드 1회). nil 이면 엔드포인트가 503.
	mountProbe MountProbeFunc
	// v2.13.7: 운영 설정 조회·검증·변경(INT-07). nil 이면 /api/v1/config 경로가 503.
	configService *configapi.Service
	// configAuthorizer: nil 이면 인가를 하지 않는다(단위 시험·클라이언트 없는 기동).
	configAuthorizer configapi.Authorizer
	configHistory    ConfigHistoryFunc
	contextStore     controller.ContextStore
	reservations     ReservationLister
	nodeStoragePush  nodestoragestate.Push
}

// SetNodeStoragePush는 노드 상태 push 수신기다. 토큰이 비어 있으면 경로는 404 다.
func (h *Handler) SetNodeStoragePush(p nodestoragestate.Push) {
	h.nodeStoragePush = p
}

// SetSnapshotRepository는 StorageSnapshot 저장소를 주입한다(nil이면 503 응답). main 배선은 Task 4.
func (h *Handler) SetSnapshotRepository(r SnapshotRepository) {
	h.snapshotRepo = r
}

// SetContextStore는 Context CAS 저장소를 주입한다(nil이면 503 응답). main 배선은 Task 4.
func (h *Handler) SetContextStore(s controller.ContextStore) {
	h.contextStore = s
}

// NewHandlerWithDiagnosis는 Context diagnosis 기록 서비스를 주입한 API handler를 생성한다.
func NewHandlerWithDiagnosis(migrationController *controller.MigrationController, autoscalingController *controller.AutoscalingController, loadbalancingController *controller.LoadbalancingController, provisioningController *controller.ProvisioningController, preemptionController *controller.PreemptionController, cachingController *controller.CachingController, insightController *controller.InsightController, etriHTTPHandler *etri.HTTPHandler, diagnosisService *controller.DiagnosisService, actionFacade ...*operatorfacade.Facade) *Handler {
	handler := NewHandler(migrationController, autoscalingController, loadbalancingController, provisioningController, preemptionController, cachingController, insightController, etriHTTPHandler, actionFacade...)
	handler.diagnosisService = diagnosisService
	return handler
}

// NewHandler creates a new API handler
func NewHandler(migrationController *controller.MigrationController, autoscalingController *controller.AutoscalingController, loadbalancingController *controller.LoadbalancingController, provisioningController *controller.ProvisioningController, preemptionController *controller.PreemptionController, cachingController *controller.CachingController, insightController *controller.InsightController, etriHTTPHandler *etri.HTTPHandler, actionFacade ...*operatorfacade.Facade) *Handler {
	facade := operatorfacade.NewFacade()
	if len(actionFacade) > 0 && actionFacade[0] != nil {
		facade = actionFacade[0]
	}
	return &Handler{
		migrationController:     migrationController,
		autoscalingController:   autoscalingController,
		loadbalancingController: loadbalancingController,
		provisioningController:  provisioningController,
		preemptionController:    preemptionController,
		cachingController:       cachingController,
		insightController:       insightController,
		etriHTTPHandler:         etriHTTPHandler,
		actionFacade:            facade,
	}
}

// SetupRoutes configures the HTTP routes
func (h *Handler) SetupRoutes() *gin.Engine {
	router := gin.Default()

	// Add middleware
	router.Use(gin.Logger())
	router.Use(gin.Recovery())
	router.Use(corsMiddleware())

	// Health check endpoint
	router.GET("/health", h.healthCheck)

	// Migration API endpoints
	v1 := router.Group("/api/v1")
	{
		v1.POST("/migrations", h.createMigration)
		v1.GET("/migrations/:id", h.getMigration)
		v1.GET("/migrations/:id/status", h.getMigrationStatus)
		v1.GET("/stage-execution-plans", h.getStageExecutionPlan)
		v1.POST("/actions/plans", h.dryRunActionPlan)
		v1.POST("/actions", h.executeActionPlan)
		v1.GET("/actions/:action_id", h.getActionPlan)
		v1.GET("/actions/:action_id/result", h.getActionResult)
		v1.GET("/actions/idempotency/:key", h.getActionResultByIdempotencyKey)
		v1.GET("/actions/idempotency/:key/plan", h.getActionPlanByIdempotencyKey)
		v1.POST("/contexts/diagnosis", h.recordDiagnosis)
		// PUT/GET은 POST와 다른 메서드 트리라 정적 경로 "/contexts/diagnosis"와 충돌하지 않는다.
		v1.PUT("/contexts/:context_id", h.putContext)
		v1.GET("/contexts/:context_id", h.getContext)
		v1.GET("/metrics", h.getMetrics)
		v1.GET("/operator-history", h.getOperatorHistory)
		// 토큰이 없으면 404. 토큰 값은 로그에 남기지 않는다.
		v1.POST("/node-storage-states", gin.WrapH(h.nodeStoragePush))
		v1.POST("/storage-snapshots", h.ingestStorageSnapshot)
		v1.GET("/storage-snapshots/latest", h.getLatestStorageSnapshotByTrace)
		v1.GET("/storage-snapshots", h.listStorageSnapshots)
		h.registerTierRoutes(v1)
		h.registerReservationRoutes(v1)
		v1.GET("/diagnosis/inefficiency", h.diagnoseInefficiency)
		v1.GET("/match/preview", h.previewMatch)
		v1.POST("/mount-probe", h.probeMount)

		// 운영 설정(INT-07): 조회·검증. 변경(PUT)은 T4 에서 같은 경로에 붙는다.
		v1.GET("/config", h.listConfig)
		v1.GET("/config/:resource", h.getConfig)
		v1.POST("/config/:resource/validate", h.validateConfig)
		v1.PUT("/config/:resource", h.putConfig)
		v1.GET("/config-changes", h.getConfigChanges)

		// Autoscaling API endpoints
		v1.POST("/autoscaling", h.createAutoscaler)
		v1.GET("/autoscaling/:id", h.getAutoscaler)
		v1.DELETE("/autoscaling/:id", h.deleteAutoscaler)
		v1.GET("/autoscaling", h.listAutoscalers)
		v1.GET("/autoscaling/metrics", h.getAutoscalingMetrics)

		// Loadbalancing API endpoints
		v1.POST("/loadbalancing", h.createLoadbalancing)
		v1.GET("/loadbalancing/:id", h.getLoadbalancing)
		v1.DELETE("/loadbalancing/:id", h.cancelLoadbalancing)
		v1.GET("/loadbalancing", h.listLoadbalancing)
		v1.GET("/loadbalancing/metrics", h.getLoadbalancingMetrics)

		// Provisioning API endpoints
		v1.POST("/provisioning", h.createProvisioning)
		v1.GET("/provisioning/:id", h.getProvisioning)
		v1.DELETE("/provisioning/:id", h.deleteProvisioning)
		v1.GET("/provisioning", h.listProvisioning)
		v1.GET("/provisioning/recommend/:workload_type", h.getProvisioningRecommendation)
		v1.GET("/provisioning/metrics", h.getProvisioningMetrics)

		// Preemption API endpoints
		v1.POST("/preemption", h.createPreemption)
		v1.GET("/preemption/:id", h.getPreemption)
		v1.GET("/preemption", h.listPreemptions)
		v1.GET("/preemption/metrics", h.getPreemptionMetrics)

		// Caching API endpoints (글로벌 캐싱)
		v1.POST("/caching", h.createCache)
		v1.GET("/caching/:id", h.getCache)
		v1.DELETE("/caching/:id", h.deleteCache)
		v1.GET("/caching", h.listCaches)
		v1.POST("/caching/:id/evict", h.evictCache)
		v1.POST("/caching/:id/warmup", h.warmupCache)
		v1.POST("/caching/:id/migrate", h.migrateCache)
		v1.POST("/caching/policy", h.applyPolicyDecision)
		v1.GET("/caching/metrics", h.getCachingMetrics)

		// Insight API endpoints (워크로드 시그니처 수집)
		v1.POST("/insight/report", h.receiveInsightReport)
		v1.GET("/insight/progress", h.listInsightProgress)
		v1.GET("/insight/signatures", h.listInsightSignatures)
		v1.GET("/insight/signatures/:namespace/:name", h.getInsightSignature)
		v1.GET("/insight/metrics", h.getInsightMetrics)

		// ETRI integration endpoints (external interface)
		etriGroup := v1.Group("/etri")
		if h.etriHTTPHandler != nil {
			h.etriHTTPHandler.RegisterRoutes(etriGroup)
		}
	}

	return router
}

// getActionPlan은 action_id로 저장된 ActionPlan을 반환한다.
func (h *Handler) getActionPlan(c *gin.Context) {
	plan, err := h.actionFacade.GetAction(c.Request.Context(), c.Param("action_id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, plan)
}

// getActionResult은 action_id로 저장된 ActionResult를 반환한다.
func (h *Handler) getActionResult(c *gin.Context) {
	result, err := h.actionFacade.GetActionResult(c.Request.Context(), c.Param("action_id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}

// getActionResultByIdempotencyKey는 idempotency key로 저장된 ActionResult를 반환한다.
func (h *Handler) getActionResultByIdempotencyKey(c *gin.Context) {
	result, err := h.actionFacade.GetActionResultByIdempotencyKey(c.Request.Context(), c.Param("key"))
	if err != nil || result == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "action result not found"})
		return
	}
	c.JSON(http.StatusOK, result)
}

// getActionPlanByIdempotencyKey는 idempotency key로 저장된 ActionPlan을 반환한다.
func (h *Handler) getActionPlanByIdempotencyKey(c *gin.Context) {
	plan, err := h.actionFacade.GetActionByIdempotencyKey(c.Request.Context(), c.Param("key"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "action plan not found"})
		return
	}
	c.JSON(http.StatusOK, plan)
}

type diagnosisRecordRequest struct {
	Snapshot types.StorageSnapshotV1 `json:"snapshot"`
	Input    metrics.DiagnosisInput  `json:"input"`
}

// recordDiagnosis는 주입된 YAML 규칙 기반 DiagnosisService로 Context diagnosis를 기록한다.
func (h *Handler) recordDiagnosis(c *gin.Context) {
	if h.diagnosisService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Diagnosis service is not configured"})
		return
	}
	var request diagnosisRecordRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid diagnosis request", "details": err.Error()})
		return
	}
	updated, err := h.diagnosisService.Record(c.Request.Context(), &request.Snapshot, request.Input)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Diagnosis recording failed", "details": err.Error()})
		return
	}
	c.JSON(http.StatusOK, updated)
}

// executeActionPlan은 Migration만 공통 실행 경로로 전달하고 기본 설정에서는 dry-run 결과를 반환한다.
func (h *Handler) executeActionPlan(c *gin.Context) {
	var plan types.ActionPlanV1
	if err := c.ShouldBindJSON(&plan); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid ActionPlan format", "details": err.Error()})
		return
	}
	result, err := h.actionFacade.Submit(c.Request.Context(), &plan)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Action execution failed", "details": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, result)
}

// dryRunActionPlan은 ActionPlanV1의 실행 전 검증만 수행한다.
func (h *Handler) dryRunActionPlan(c *gin.Context) {
	var plan types.ActionPlanV1
	if err := c.ShouldBindJSON(&plan); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid ActionPlan format", "details": err.Error()})
		return
	}
	result := h.actionFacade.DryRun(&plan)
	status := http.StatusOK
	if result.Status == types.ActionResultRejected {
		status = http.StatusBadRequest
	} else if result.Status == types.ActionResultDuplicate {
		status = http.StatusConflict
	} else if result.Status == types.ActionResultExecutionDisabled {
		status = http.StatusNotImplemented
	}
	c.JSON(status, result)
}

// healthCheck provides a simple health check endpoint
func (h *Handler) healthCheck(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":  "healthy",
		"service": "ai-storage-orchestrator",
		"version": "1.0.0",
	})
}

// createMigration handles POST /api/v1/migrations
func (h *Handler) createMigration(c *gin.Context) {
	var req types.MigrationRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	// Validate required fields
	if err := h.validateMigrationRequest(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Validation failed",
			"details": err.Error(),
		})
		return
	}

	// Set default timeout if not provided
	if req.Timeout == 0 {
		req.Timeout = 600 // 10 minutes default
	}

	// Start migration
	response, err := h.migrationController.StartMigration(&req)
	if err != nil {
		var waitingErr *k8s.WaitingForTargetError
		if errors.As(err, &waitingErr) {
			c.JSON(http.StatusTooEarly, gin.H{
				"error":      "Target is not ready yet",
				"error_code": "WaitingForTarget",
				"status":     "waiting_for_target",
				"details":    err.Error(),
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to start migration",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusAccepted, response)
}

// getMigration handles GET /api/v1/migrations/:id
func (h *Handler) getMigration(c *gin.Context) {
	migrationID := c.Param("id")

	response, err := h.migrationController.GetMigrationStatus(migrationID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Migration not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// getMigrationStatus handles GET /api/v1/migrations/:id/status
func (h *Handler) getMigrationStatus(c *gin.Context) {
	migrationID := c.Param("id")

	response, err := h.migrationController.GetMigrationStatus(migrationID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Migration not found",
			"details": err.Error(),
		})
		return
	}

	// Return simplified status response
	statusResponse := gin.H{
		"migration_id": response.MigrationID,
		"status":       response.Status,
		"message":      response.Message,
	}

	// Add timing information if available
	if response.Details != nil {
		statusResponse["start_time"] = response.Details.StartTime
		if response.Details.EndTime != nil {
			statusResponse["end_time"] = response.Details.EndTime
		}
		if response.Details.Duration != nil {
			statusResponse["duration_seconds"] = response.Details.Duration.Seconds()
		}
	}

	c.JSON(http.StatusOK, statusResponse)
}

// getMetrics handles GET /api/v1/metrics
func (h *Handler) getMetrics(c *gin.Context) {
	metrics := h.migrationController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// getStageExecutionPlan handles GET /api/v1/stage-execution-plans?namespace=...&run_id=...&target_stage=...
func (h *Handler) getStageExecutionPlan(c *gin.Context) {
	namespace := c.Query("namespace")
	runID := c.Query("run_id")
	targetStage := c.Query("target_stage")
	if namespace == "" || runID == "" || targetStage == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "namespace, run_id, and target_stage are required",
		})
		return
	}
	plan, err := h.migrationController.GetStageExecutionPlan(namespace, runID, targetStage)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "StageExecutionPlan not found",
			"details": err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, plan)
}

// validateMigrationRequest validates the migration request
func (h *Handler) validateMigrationRequest(req *types.MigrationRequest) error {
	hasPodPair := strings.TrimSpace(req.PodName) != "" && strings.TrimSpace(req.PodNamespace) != ""
	hasWorkloadPair := strings.TrimSpace(req.WorkloadName) != "" && strings.TrimSpace(req.WorkloadNamespace) != ""
	if !hasPodPair && !hasWorkloadPair {
		return fmt.Errorf("either pod_name+pod_namespace or workload_name+workload_namespace is required")
	}
	if req.TargetNode == "" {
		return fmt.Errorf("target_node is required")
	}
	if strings.TrimSpace(req.SourceNode) != "" && req.SourceNode == req.TargetNode {
		// WHY: 단일 노드 데모 클러스터에서는 교체 대상 노드가 없어 파이프라인 검증만
		//      same-node 로 수행한다. 운영 환경에서는 기본적으로 금지한다.
		if !allowSameNodeMigration() {
			return fmt.Errorf("source_node and target_node cannot be the same")
		}
	}
	if req.Timeout < 0 {
		return fmt.Errorf("timeout must be non-negative")
	}

	return nil
}

// allowSameNodeMigration은 단일 노드 데모에서 migration 파이프라인 검증을 허용한다.
func allowSameNodeMigration() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_SAME_NODE_MIGRATION"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// createAutoscaler handles POST /api/v1/autoscaling
func (h *Handler) createAutoscaler(c *gin.Context) {
	var req types.AutoscalingRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	response, err := h.autoscalingController.CreateAutoscaler(&req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to create autoscaler",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusCreated, response)
}

// getAutoscaler handles GET /api/v1/autoscaling/:id
func (h *Handler) getAutoscaler(c *gin.Context) {
	autoscalerID := c.Param("id")

	response, err := h.autoscalingController.GetAutoscaler(autoscalerID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Autoscaler not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// deleteAutoscaler handles DELETE /api/v1/autoscaling/:id
func (h *Handler) deleteAutoscaler(c *gin.Context) {
	autoscalerID := c.Param("id")

	err := h.autoscalingController.DeleteAutoscaler(autoscalerID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Failed to delete autoscaler",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":       "Autoscaler deleted successfully",
		"autoscaler_id": autoscalerID,
	})
}

// listAutoscalers handles GET /api/v1/autoscaling
func (h *Handler) listAutoscalers(c *gin.Context) {
	autoscalers := h.autoscalingController.ListAutoscalers()
	c.JSON(http.StatusOK, gin.H{
		"autoscalers": autoscalers,
		"count":       len(autoscalers),
	})
}

// getAutoscalingMetrics handles GET /api/v1/autoscaling/metrics
func (h *Handler) getAutoscalingMetrics(c *gin.Context) {
	metrics := h.autoscalingController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// corsMiddleware provides CORS support
func corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Origin, Content-Type, Content-Length, Accept-Encoding, Authorization")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	}
}

// ============================================================================
// Loadbalancing Handlers
// ============================================================================

// createLoadbalancing handles POST /api/v1/loadbalancing
func (h *Handler) createLoadbalancing(c *gin.Context) {
	var req types.LoadbalancingRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	jobID, err := h.loadbalancingController.StartLoadbalancing(&req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "Failed to start loadbalancing",
			"details": err.Error(),
		})
		return
	}

	// Get job details
	response, err := h.loadbalancingController.GetLoadbalancingJob(jobID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "Loadbalancing started but failed to retrieve details",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusCreated, response)
}

// getLoadbalancing handles GET /api/v1/loadbalancing/:id
func (h *Handler) getLoadbalancing(c *gin.Context) {
	jobID := c.Param("id")

	response, err := h.loadbalancingController.GetLoadbalancingJob(jobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Loadbalancing job not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// cancelLoadbalancing handles DELETE /api/v1/loadbalancing/:id
func (h *Handler) cancelLoadbalancing(c *gin.Context) {
	jobID := c.Param("id")

	if err := h.loadbalancingController.CancelLoadbalancing(jobID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to cancel loadbalancing",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Loadbalancing job cancelled successfully",
		"job_id":  jobID,
	})
}

// listLoadbalancing handles GET /api/v1/loadbalancing
func (h *Handler) listLoadbalancing(c *gin.Context) {
	jobs := h.loadbalancingController.ListLoadbalancingJobs()
	c.JSON(http.StatusOK, gin.H{
		"loadbalancing_jobs": jobs,
		"count":              len(jobs),
	})
}

// getLoadbalancingMetrics handles GET /api/v1/loadbalancing/metrics
func (h *Handler) getLoadbalancingMetrics(c *gin.Context) {
	metrics := h.loadbalancingController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// ========================================
// Provisioning API Handlers
// ========================================

// createProvisioning handles POST /api/v1/provisioning
func (h *Handler) createProvisioning(c *gin.Context) {
	var req types.ProvisioningRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	response, err := h.provisioningController.CreateProvisioning(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to create provisioning",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusCreated, response)
}

// getProvisioning handles GET /api/v1/provisioning/:id
func (h *Handler) getProvisioning(c *gin.Context) {
	provisioningID := c.Param("id")

	response, err := h.provisioningController.GetProvisioning(provisioningID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Provisioning not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// deleteProvisioning handles DELETE /api/v1/provisioning/:id
func (h *Handler) deleteProvisioning(c *gin.Context) {
	provisioningID := c.Param("id")

	if err := h.provisioningController.DeleteProvisioning(provisioningID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to delete provisioning",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":         "Provisioning deleted successfully",
		"provisioning_id": provisioningID,
	})
}

// listProvisioning handles GET /api/v1/provisioning
func (h *Handler) listProvisioning(c *gin.Context) {
	provisionings := h.provisioningController.ListProvisionings()
	c.JSON(http.StatusOK, gin.H{
		"provisionings": provisionings,
		"count":         len(provisionings),
	})
}

// getProvisioningRecommendation handles GET /api/v1/provisioning/recommend/:workload_type
func (h *Handler) getProvisioningRecommendation(c *gin.Context) {
	workloadType := c.Param("workload_type")

	recommendation := h.provisioningController.GetRecommendation(workloadType)
	c.JSON(http.StatusOK, recommendation)
}

// getProvisioningMetrics handles GET /api/v1/provisioning/metrics
func (h *Handler) getProvisioningMetrics(c *gin.Context) {
	metrics := h.provisioningController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// ========================================
// Preemption API Handlers
// ========================================

// createPreemption handles POST /api/v1/preemption
func (h *Handler) createPreemption(c *gin.Context) {
	var req types.PreemptionRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	response, err := h.preemptionController.StartPreemption(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to start preemption",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusCreated, response)
}

// getPreemption handles GET /api/v1/preemption/:id
func (h *Handler) getPreemption(c *gin.Context) {
	preemptionID := c.Param("id")

	response, err := h.preemptionController.GetPreemption(preemptionID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Preemption job not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// listPreemptions handles GET /api/v1/preemption
func (h *Handler) listPreemptions(c *gin.Context) {
	preemptions := h.preemptionController.ListPreemptions()
	c.JSON(http.StatusOK, gin.H{
		"preemptions": preemptions,
		"count":       len(preemptions),
	})
}

// getPreemptionMetrics handles GET /api/v1/preemption/metrics
func (h *Handler) getPreemptionMetrics(c *gin.Context) {
	metrics := h.preemptionController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// ========================================
// Caching API Handlers (글로벌 캐싱)
// ========================================

// createCache handles POST /api/v1/caching
func (h *Handler) createCache(c *gin.Context) {
	var req types.CachingRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	response, err := h.cachingController.CreateCache(&req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to create cache",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusCreated, response)
}

// getCache handles GET /api/v1/caching/:id
func (h *Handler) getCache(c *gin.Context) {
	cacheID := c.Param("id")

	response, err := h.cachingController.GetCache(cacheID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Cache not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// deleteCache handles DELETE /api/v1/caching/:id
func (h *Handler) deleteCache(c *gin.Context) {
	cacheID := c.Param("id")

	if err := h.cachingController.DeleteCache(cacheID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to delete cache",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":  "Cache deleted successfully",
		"cache_id": cacheID,
	})
}

// listCaches handles GET /api/v1/caching
func (h *Handler) listCaches(c *gin.Context) {
	caches := h.cachingController.ListCaches()
	c.JSON(http.StatusOK, gin.H{
		"caches": caches,
		"count":  len(caches),
	})
}

// evictCache handles POST /api/v1/caching/:id/evict
func (h *Handler) evictCache(c *gin.Context) {
	cacheID := c.Param("id")

	if err := h.cachingController.EvictCache(cacheID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to evict cache",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":  "Cache eviction started",
		"cache_id": cacheID,
	})
}

// warmupCache handles POST /api/v1/caching/:id/warmup
func (h *Handler) warmupCache(c *gin.Context) {
	cacheID := c.Param("id")

	var req types.CacheWarmupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		// Use default warmup if no body provided
		req = types.CacheWarmupRequest{
			CacheID: cacheID,
			Async:   true,
		}
	} else {
		req.CacheID = cacheID
	}

	if err := h.cachingController.WarmupCache(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to warmup cache",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":  "Cache warmup started",
		"cache_id": cacheID,
		"async":    req.Async,
	})
}

// migrateCache handles POST /api/v1/caching/:id/migrate
func (h *Handler) migrateCache(c *gin.Context) {
	cacheID := c.Param("id")

	var req types.TierMigrationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}
	req.CacheID = cacheID

	if err := h.cachingController.MigrateTier(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to migrate cache tier",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":     "Cache tier migration started",
		"cache_id":    cacheID,
		"target_tier": req.TargetTier,
	})
}

// applyPolicyDecision handles POST /api/v1/caching/policy
// 정책 엔진으로부터 받은 캐싱 결정 적용
func (h *Handler) applyPolicyDecision(c *gin.Context) {
	var decision types.CachePolicyDecision

	if err := c.ShouldBindJSON(&decision); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	if err := h.cachingController.ApplyPolicyDecision(&decision); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to apply policy decision",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "Policy decision applied successfully",
		"action":  decision.Action,
	})
}

// getCachingMetrics handles GET /api/v1/caching/metrics
func (h *Handler) getCachingMetrics(c *gin.Context) {
	metrics := h.cachingController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// ========================================
// Insight API Handlers (워크로드 시그니처)
// ========================================

// receiveInsightReport handles POST /api/v1/insight/report
// Receives workload signature reports from insight-trace sidecars
func (h *Handler) receiveInsightReport(c *gin.Context) {
	var report types.InsightReport

	if err := c.ShouldBindJSON(&report); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Invalid request format",
			"details": err.Error(),
		})
		return
	}

	response, err := h.insightController.ReceiveReport(&report)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Failed to process insight report",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, response)
}

// listInsightSignatures handles GET /api/v1/insight/signatures
func (h *Handler) listInsightSignatures(c *gin.Context) {
	signatures := h.insightController.ListSignatures()
	c.JSON(http.StatusOK, gin.H{
		"signatures": signatures,
		"count":      len(signatures),
	})
}

// getInsightSignature handles GET /api/v1/insight/signatures/:namespace/:name
func (h *Handler) getInsightSignature(c *gin.Context) {
	namespace := c.Param("namespace")
	name := c.Param("name")

	signature, err := h.insightController.GetSignature(namespace, name)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Signature not found",
			"details": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, signature)
}

// getInsightMetrics handles GET /api/v1/insight/metrics
func (h *Handler) getInsightMetrics(c *gin.Context) {
	metrics := h.insightController.GetMetrics()
	c.JSON(http.StatusOK, metrics)
}

// listInsightProgress handles GET /api/v1/insight/progress (v2.13 item 6: 워크로드 처리율·최고 대비 하락, 트리거 신호)
func (h *Handler) listInsightProgress(c *gin.Context) {
	list := h.insightController.ProgressList()
	c.JSON(http.StatusOK, gin.H{"progress": list, "count": len(list)})
}
