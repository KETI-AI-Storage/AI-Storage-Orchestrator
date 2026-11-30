// Package main은 AI Storage Orchestrator 서버를 시작한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ai-storage-orchestrator/pkg/apis"
	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/configapi"
	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/enrich"
	"ai-storage-orchestrator/pkg/etri"
	"ai-storage-orchestrator/pkg/etri/pb"
	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/ketiinfo"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/mountkey"
	"ai-storage-orchestrator/pkg/mountprobe"
	nodeStorageState "ai-storage-orchestrator/pkg/nodestoragestate"
	"ai-storage-orchestrator/pkg/operatorfacade"
	"ai-storage-orchestrator/pkg/reservation"
	"ai-storage-orchestrator/pkg/storagebackend"
	"ai-storage-orchestrator/pkg/tier"

	"google.golang.org/grpc"
	"k8s.io/client-go/dynamic"
)

func main() {
	rulesPath := os.Getenv("DIAGNOSIS_RULES_PATH")
	if rulesPath == "" {
		rulesPath = "configs/diagnosis-rules-v1.yaml"
	}
	diagnosisRules, err := metrics.LoadDiagnosisThresholds(rulesPath)
	if err != nil {
		log.Fatalf("Failed to load diagnosis rules: %v", err)
	}
	// Get configuration from environment variables
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	kubeconfig := os.Getenv("KUBECONFIG")

	// ConfigMap(config.yaml) 로드. ConfigMap 이 optional 이라 파일이 없을 수 있는데,
	// 그 경우 Load 가 빌트인 기본값을 돌려주므로 fatal 로 막지 않고 경고만 남기고 진행한다.
	appCfg, cfgErr := config.LoadDefault()
	if cfgErr != nil {
		log.Printf("WARN: failed to load config (using built-in defaults): %v", cfgErr)
		appCfg = &config.Config{Provisioning: config.DefaultProvisioningConfig()}
	}

	log.Println("Starting AI Storage Orchestrator...")
	// Initialize Kubernetes client
	k8sClient, err := k8s.NewClient(kubeconfig)
	if err != nil {
		log.Fatalf("Failed to create Kubernetes client: %v", err)
	}
	log.Println("Kubernetes client initialized successfully")

	// Storage backend hints (Layer B, best-effort) go through the storage backend adapter
	// (STORAGE_BACKEND_ADAPTER=none|stub|mantafs|flexa, default none). No adapter reaches a real
	// backend in this release: each hint is recorded/logged as not_connected or stub, never as sent.
	backendHints, err := storagebackend.NewHintBridgeFromEnv(os.Getenv, log.Default())
	if err != nil {
		log.Fatalf("storage backend adapter: %v", err)
	}
	backendCaps := backendHints.Adapter().Capabilities()
	log.Printf("[storage-backend] adapter=%s connected=%v reason=%q", backendCaps.Adapter, backendCaps.Connected, backendCaps.Reason)
	gluesysClient := backendHints
	// v2.13 bundle 3 item 8: 노드 로컬 스토리지 상태 조회 → NodeStorageState CR(NODE_STORAGE_STATE_ENABLED, 기본 꺼짐).
	// 꺼져 있으면 노드 조회·CR 쓰기 없음. 켜져도 지금 어댑터는 실측이 없어 source=stub|none·quality=missing 만 쓴다.
	if nodeStorageState.Enabled(os.Getenv) {
		nssDyn, nssErr := dynamic.NewForConfig(k8sClient.RestConfig())
		if nssErr != nil {
			log.Fatalf("[NODE-STORAGE] dynamic client: %v", nssErr)
		}
		if _, nssErr = nodeStorageState.StartFromEnv(context.Background(), os.Getenv, backendHints.Adapter(), k8sClient.Clientset(), nssDyn, log.Default()); nssErr != nil {
			log.Fatalf("[NODE-STORAGE] %v", nssErr)
		}
	} else {
		log.Printf("[NODE-STORAGE] node storage state writer disabled (%s not true)", nodeStorageState.EnvEnabled)
	}
	// KETI 정보 Redis 기록기(KETI_INFO_ENABLED, 기본 꺼짐): 데이터셋 PVC↔Lustre 경로, 워크플로 단계 시작·종료를
	// KETI 가 운영하는 별도 Redis 에 남긴다. 글루시스 Redis 에는 쓰지 않는다. 꺼져 있으면 접속조차 하지 않는다.
	if _, started := ketiinfo.StartFromEnv(context.Background(), os.Getenv, k8sClient.Clientset(), log.Default()); started {
		log.Printf("[keti-info] publisher enabled")
	} else {
		log.Printf("[keti-info] publisher disabled (KETI_INFO_ENABLED not true or KETI_INFO_REDIS_ADDR unset)")
	}

	stagePlanStore := controller.NewStageExecutionPlanStore()
	contextPersistence := controller.ContextPersistenceConfig{}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_EXECUTION_CONTEXT_PERSISTENCE")), "true") {
		contextStore := controller.NewConfigMapContextStore(k8sClient.Clientset(), controller.WithContextTTL(durationFromEnv("CONTEXT_TTL", 0)))
		contextPersistence = controller.ContextPersistenceConfig{Enabled: true, Store: contextStore}
		go contextStore.StartGarbageCollector(context.Background())
		log.Println("Execution Context persistence enabled")
	}
	diagnosisService := &controller.DiagnosisService{Store: contextPersistence.Store, Rules: diagnosisRules}

	// Initialize migration controller
	migrationController := controller.NewMigrationController(k8sClient, gluesysClient, stagePlanStore, contextPersistence)
	// v2.13 bundle 3 item 5: 이동 작업 CPU·대역폭 상한(MIGRATION_WORK_CAPS_ENABLED, 기본 꺼짐; MIGRATION_WORK_CPU_LIMIT,
	// MIGRATION_WORK_MEMORY_LIMIT, MIGRATION_WORK_BANDWIDTH_MBPS). 대상은 오케스트레이터가 만든 복사 보조 파드뿐(사용자 컨테이너 불변).
	workCaps := k8s.LoadWorkCaps(os.Getenv)
	migrationController.SetWorkCaps(workCaps)
	log.Printf("[CAPS] migration work caps: enabled=%v cpu=%q mem=%q bw_mbps=%d notes=%q", workCaps.Enabled, workCaps.CPULimit, workCaps.MemoryLimit, workCaps.BandwidthMbps, workCaps.Notes)
	// v2.13 item 8: Soft-Reserve + Two-Phase Commit (labelled ConfigMaps the scheduler also reads) and
	// Kueue A (moved Kueue-admitted training is a Kueue Job). MIGRATION_RESERVATION_ENABLED=false turns 2PC off.
	var reservationManager *reservation.Manager
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_RESERVATION_ENABLED")), "false") {
		reservationNamespace := envOr("RESERVATION_NAMESPACE", envOr("MIGRATION_STATE_NAMESPACE", "kube-system"))
		reservationManager = &reservation.Manager{
			Store:     reservation.NewConfigMapStore(k8sClient.Clientset(), reservationNamespace),
			Client:    k8sClient.Clientset(),
			TTL:       durationFromEnv("MIGRATION_RESERVATION_TTL", reservation.DefaultTTL),
			Retention: durationFromEnv("MIGRATION_RESERVATION_RETENTION", reservation.DefaultRetention),
			RackLabel: envOr("MIGRATION_RESERVATION_RACK_LABEL", reservation.DefaultRackLabel),
		}
		migrationController.SetReservationManager(reservationManager)
		go reservationManager.Run(context.Background(), durationFromEnv("MIGRATION_RESERVATION_GC_INTERVAL", time.Minute))
		log.Printf("[2PC] soft reservation enabled namespace=%s ttl=%s retention=%s rack_label=%s", reservationNamespace, durationFromEnv("MIGRATION_RESERVATION_TTL", reservation.DefaultTTL), durationFromEnv("MIGRATION_RESERVATION_RETENTION", reservation.DefaultRetention), reservationManager.RackLabelKey())
	} else {
		log.Printf("[2PC] soft reservation disabled (MIGRATION_RESERVATION_ENABLED=false)")
	}
	if dyn, dynErr := dynamic.NewForConfig(k8sClient.RestConfig()); dynErr == nil {
		migrationController.SetKueueWorkloads(k8s.KueueWorkloadReader{Dynamic: dyn})
	} else {
		log.Printf("[KueueA] dynamic client unavailable — Kueue-admitted Jobs will not be migrated: %v", dynErr)
	}
	// Initialize insight controller (워크로드 시그니처 수집; v2.13: 진행 읽기 → 마이그레이션 효과 판정)
	insightController := controller.NewInsightController()
	log.Println("Insight controller initialized")
	log.Println("Migration controller initialized")
	actionFacade := operatorfacade.NewFacade()
	// snapshotRepo는 MIGRATION_CLOSED_LOOP_ENABLED일 때만 생성된다(Task 4: handler에도 주입해
	// /api/v1/storage-snapshots* 엔드포인트가 io-probe 실측을 저장/조회할 수 있게 한다).
	var snapshotRepo apis.SnapshotRepository
	// v2.13 item 7: loadbalance 이동 실행기 — closed loop 가 켜졌을 때만 있다(없으면 loadbalance 는 이동하지 않는다).
	var loadbalanceMoves controller.LoadbalanceMoveExecutor
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_CLOSED_LOOP_ENABLED")), "true") {
		if contextPersistence.Store == nil {
			log.Fatalf("Migration Closed Loop requires ENABLE_EXECUTION_CONTEXT_PERSISTENCE=true")
		}
		effectRulesPath := strings.TrimSpace(os.Getenv("MIGRATION_EFFECT_RULES_PATH"))
		if effectRulesPath == "" {
			effectRulesPath = "configs/effect-rules-v1.yaml"
		}
		effectRules, loadErr := operatorfacade.LoadEffectRules(effectRulesPath)
		if loadErr != nil {
			log.Fatalf("Failed to load migration effect rules: %v", loadErr)
		}
		actionStore := operatorfacade.NewConfigMapActionResultStore(k8sClient.Clientset())
		migrationController.SetMigrationJobStore(controller.NewConfigMapMigrationJobStore(k8sClient.Clientset()))
		snapshotNamespace := strings.TrimSpace(os.Getenv("MIGRATION_STATE_NAMESPACE"))
		if snapshotNamespace == "" {
			snapshotNamespace = "default"
		}
		pollingDeadline := durationFromEnv("MIGRATION_POLL_DEADLINE", 5*time.Minute)
		migrationRunner := operatorfacade.ControllerMigrationRunner{Controller: migrationController, Timeout: pollingDeadline}
		configMapSnapshotRepo := operatorfacade.NewConfigMapSnapshotRepository(k8sClient.Clientset(), snapshotNamespace)
		snapshotRepo = configMapSnapshotRepo
		// v2.13: 옛 스냅샷 ConfigMap에 trace 라벨을 1회 단다(trace 조회가 전체 LIST를 하지 않도록). 실패해도 조회는 동작한다.
		go func() {
			start := time.Now()
			n, err := configMapSnapshotRepo.BackfillTraceLabels(context.Background())
			log.Printf("[snapshot] trace label backfill: labelled=%d err=%v took=%s", n, err, time.Since(start).Round(time.Millisecond))
		}()
		// Metric Provider(입력 소스)는 설정으로만 선택한다. 기본은 prometheus로 기존 동작과 동일하다.
		// scenario는 운영 오작동 방지를 위해 METRIC_PROVIDER_ALLOW_SCENARIO=true opt-in이 없으면 시작을 거부한다.
		storageReader, readerErr := metrics.NewStorageMetricReader(metrics.MetricProviderConfig{
			Kind:          os.Getenv("METRIC_PROVIDER"),
			PrometheusURL: os.Getenv("PROMETHEUS_URL"),
			ScenarioPath:  os.Getenv("METRIC_SCENARIO_PATH"),
			AllowScenario: strings.EqualFold(strings.TrimSpace(os.Getenv("METRIC_PROVIDER_ALLOW_SCENARIO")), "true"),
		})
		if readerErr != nil {
			log.Fatalf("Failed to configure metric provider: %v", readerErr)
		}
		reportRule := operatorfacade.ReportRuleFromEnv(os.Getenv)
		// 피드백 목적지 endpoint(미설정 목적지는 outbox 를 만들지 않고 result.feedback 에 not_configured 로 남김).
		feedbackEndpoints := operatorfacade.FeedbackEndpoints{"insight-feedback": os.Getenv("INSIGHT_FEEDBACK_URL"), "policy-feedback": os.Getenv("POLICY_FEEDBACK_URL")}
		for _, destination := range operatorfacade.FeedbackDestinations {
			if !feedbackEndpoints.Configured(destination) {
				log.Printf("[P6] feedback destination %s not configured: no outbox entries (result.feedback.%s=not_configured)", destination, destination)
			}
		}
		loop := operatorfacade.MigrationClosedLoop{
			FeedbackEndpoints: feedbackEndpoints,
			Enabled: func() bool {
				return strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_ACTION_ENABLED")), "true")
			},
			ContextStore: contextPersistence.Store, Collector: metrics.StorageCollector{Reader: storageReader},
			Snapshots: configMapSnapshotRepo, Results: actionStore,
			Runner: migrationRunner, PollingInterval: durationFromEnv("MIGRATION_POLL_INTERVAL", time.Second), Deadline: pollingDeadline, EffectRules: effectRules,
			DiagnosisRules: diagnosisRules,
			Coordinator:    &operatorfacade.MigrationResultCoordinator{},
			Nodes:          operatorfacade.KubeMatchNodeSource{Client: k8sClient.Clientset()},
			// [P6] 이동된 파드의 첫 관측 구간을 기다리는 시간(기본 0=대기 없음, v2.9 차트/하네스에서 설정).
			AfterSnapshotWait: durationFromEnv("MIGRATION_AFTER_SNAPSHOT_WAIT", 0),
			// v2.12: CPU/MEMORY 원인 효과 판정(metrics.k8s.io), DEGRADED 뒤 1회 역이동, 워크로드(trace) 단위 안티 진동.
			Usage:            operatorfacade.KubeUsageReader{Kube: k8sClient.Clientset(), Metrics: k8sClient.MetricsClientset()},
			Progress:         insightController,
			RollbackEnabled:  !strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_ROLLBACK_ENABLED")), "false"),
			ReturnCheck:      operatorfacade.KubeReturnChecker{Kube: k8sClient.Clientset()},
			MinDwell:         durationFromEnv("MIGRATION_MIN_DWELL", 15*time.Minute),
			NoMoveBackWindow: durationFromEnv("MIGRATION_NO_MOVE_BACK_WINDOW", 30*time.Minute),
			FreezeWindow:     durationFromEnv("MIGRATION_FREEZE_WINDOW", 30*time.Minute),
			// v2.13 보고서 효과 판정(EFFECT_JUDGEMENT=report 기본, legacy 면 nil) + 비교군 노드
			Report:       reportRule,
			ControlNodes: operatorfacade.KubeControlNodes{Kube: k8sClient.Clientset()}.Names,
			// queue_contention 이동의 storage_wait_ratio 전후 판정. 기본 off.
			StorageDiagEffect: operatorfacade.StorageDiagEffectConfigFromEnv(),
		}
		log.Printf("[P6] effect judgement: rule=%s after-wait=%s rollback=%v min-dwell=%s no-move-back=%s freeze=%s",
			reportRuleText(reportRule), loop.AfterSnapshotWait, loop.RollbackEnabled, loop.MinDwell, loop.NoMoveBackWindow, loop.FreezeWindow)
		log.Printf("[P6] storage-diag effect: enabled=%v window=%s min-improvement=%.2f ingest-grace=%s",
			loop.StorageDiagEffect.Enabled, loop.StorageDiagEffect.Window, loop.StorageDiagEffect.MinImprovement, loop.StorageDiagEffect.IngestGrace)
		// [P7]→[P3] 프로필 자동 선택·2티어 비교 입력(파일이 없으면 해당 기능만 비활성, 사유 로그).
		if rules, rulesErr := metrics.LoadInefficiencyRules(configapi.EffectivePath(os.Getenv, configapi.ResInefficiencyRules)); rulesErr == nil {
			loop.InefficiencyRules = &rules
		} else {
			log.Printf("[P7] inefficiency rules unavailable for closed loop: %v", rulesErr)
		}
		if mapping, mapErr := tier.LoadMapping(configapi.EffectivePath(os.Getenv, configapi.ResTierMapping)); mapErr == nil {
			loop.TierMapping = mapping
		} else {
			log.Printf("[P3] tier mapping unavailable (2티어 비교 비활성): %v", mapErr)
		}
		migrationController.SetMigrationResultSink(&loop)
		actionFacade = operatorfacade.NewFacadeWithMigrationClosedLoop(loop)
		loadbalanceMoves = operatorfacade.LoadbalanceMoves{Kube: k8sClient.Clientset(),
			Usage:   operatorfacade.KubeUsageReader{Kube: k8sClient.Clientset(), Metrics: k8sClient.MetricsClientset()},
			Actions: actionFacade,
			// 한 이동(migration closed loop 접수→완료)을 기다리는 최대 시간. 기본 15m.
			Deadline: durationFromEnv("LOADBALANCE_MOVE_DEADLINE", 15*time.Minute)}
		actionWorker := operatorfacade.MigrationActionWorker{Loop: loop}
		if strings.EqualFold(strings.TrimSpace(os.Getenv("MIGRATION_ACTION_ENABLED")), "true") {
			go func() {
				if recoverErr := migrationController.RecoverMigrations(context.Background()); recoverErr != nil {
					log.Printf("MigrationController recovery failed: %v", recoverErr)
				}
			}()
		} else if recoverErr := migrationController.RestoreMigrationState(context.Background()); recoverErr != nil {
			log.Printf("MigrationController state restore failed: %v", recoverErr)
		}
		go actionWorker.Start(context.Background(), durationFromEnv("MIGRATION_ACTION_WORKER_INTERVAL", time.Second))
		worker := operatorfacade.OutboxWorker{Store: actionStore, Sender: operatorfacade.HTTPFeedbackSender{Endpoints: feedbackEndpoints}, Mirror: migrationRunner}
		go worker.Start(context.Background(), durationFromEnv("ACTION_OUTBOX_INTERVAL", time.Second))
	}

	// v2.13 bundle 1: operator 별 실패(DEGRADED) 롤백 스위치(SCALING/LOADBALANCE/CACHING/PROVISIONING_ROLLBACK_ENABLED, 기본 꺼짐).
	rollbackSwitches := controller.LoadOperatorRollbackSwitches(os.Getenv)
	log.Printf("[P6] operator rollback on DEGRADED: scaling=%v loadbalance=%v caching=%v provisioning=%v",
		rollbackSwitches.Scaling, rollbackSwitches.Loadbalance, rollbackSwitches.Caching, rollbackSwitches.Provisioning)

	// Initialize autoscaling controller
	autoscalingController := controller.NewAutoscalingController(k8sClient)
	autoscalingController.SetRollbackEnabled(rollbackSwitches.Scaling)
	// v2.13 item 7: replicas 변경 효과 판정(파드당 CPU 사용률 vs request, metrics.k8s.io). 규칙은 migration 과 같은
	// effect-rules 파일(relief_min_points, full_window_min_seconds)이며, 읽지 못하면 내장 기본값(10%p, 50s)임을 로그로 밝힌다.
	scalingRulesPath := envOr("MIGRATION_EFFECT_RULES_PATH", "configs/effect-rules-v1.yaml")
	scalingRules, scalingRulesErr := operatorfacade.LoadEffectRules(scalingRulesPath)
	scalingRulesSource := scalingRulesPath
	if scalingRulesErr != nil {
		scalingRules, scalingRulesSource = operatorfacade.EffectRules{}, "builtin defaults (relief_min_points=10, full_window_min_seconds=50)"
		log.Printf("[P6] scaling effect rules unavailable (%v); using %s", scalingRulesErr, scalingRulesSource)
	}
	autoscalingController.SetScalingEffectJudge(operatorfacade.ScalingEffect{
		Pods:  operatorfacade.KubeWorkloadPods{Client: k8sClient},
		Usage: operatorfacade.KubeUsageReader{Kube: k8sClient.Clientset(), Metrics: k8sClient.MetricsClientset()},
		Rules: scalingRules, RulesSource: scalingRulesSource,
		// 0 이면 rules.full_window_min_seconds. 테스트·하네스에서 짧게 줄일 수 있다.
		FullWindow: durationFromEnv("SCALING_EFFECT_FULL_WINDOW", 0),
		MaxWait:    durationFromEnv("SCALING_EFFECT_MAX_WAIT", 0),
		Report:     operatorfacade.ReportRuleFromEnv(os.Getenv),
	})
	log.Println("Autoscaling controller initialized")

	// Initialize loadbalancing controller
	loadbalancingController := controller.NewLoadbalancingController(k8sClient, migrationController)
	loadbalancingController.SetRollbackEnabled(rollbackSwitches.Loadbalance)
	// v2.13 item 7: 이동은 migration closed loop(ActionPlan: cooldown·안티 진동·P3·P6)로만, 효과는 후보 노드 CPU 사용률
	// 편차(%p)의 전후(마지막 이동 완료 뒤 전체 구간). 규칙은 migration 과 같은 effect-rules(relief_min_points, full_window).
	if loadbalanceMoves != nil {
		loadbalancingController.SetMoveExecutor(loadbalanceMoves)
	} else {
		log.Printf("[P6] loadbalance: migration closed loop is off (MIGRATION_CLOSED_LOOP_ENABLED); loadbalance plans but does not move pods")
	}
	loadbalancingController.SetEffectJudge(operatorfacade.LoadbalanceEffect{
		Usage: operatorfacade.KubeUsageReader{Kube: k8sClient.Clientset(), Metrics: k8sClient.MetricsClientset()},
		Rules: scalingRules, RulesSource: scalingRulesSource,
		FullWindow: durationFromEnv("LOADBALANCE_EFFECT_FULL_WINDOW", 0),
		MaxWait:    durationFromEnv("LOADBALANCE_EFFECT_MAX_WAIT", 0),
		Report:     operatorfacade.ReportRuleFromEnv(os.Getenv),
	})
	log.Println("Loadbalancing controller initialized")

	// Initialize provisioning controller
	provisioningController := controller.NewProvisioningController(k8sClient, gluesysClient, stagePlanStore, &appCfg.Provisioning, contextPersistence)
	provisioningController.SetRollbackEnabled(rollbackSwitches.Provisioning)
	// v2.13 item 7: 프로비저닝 효과 = claim 이 Bound 된 뒤 구간(PROVISIONING_EFFECT_WINDOW, 기본 180s) 안에
	// 그 claim 때문에 Pending 이던 워크로드 파드(blocked_pod)가 스케줄됐는지.
	provisioningController.SetProvisioningEffectJudge(operatorfacade.ProvisioningEffect{
		Reads:  operatorfacade.KubeProvisioningReads{Kube: k8sClient.Clientset()},
		Window: durationFromEnv("PROVISIONING_EFFECT_WINDOW", 0),
	})
	log.Println("Provisioning controller initialized")

	// Initialize preemption controller
	preemptionController := controller.NewPreemptionController(k8sClient)
	// v2.13 bundle 1: 회수 전 체크포인트 저장 시간(PREEMPTION_CHECKPOINT_GRACE_ENABLED, 기본 꺼짐;
	// PREEMPTION_CHECKPOINT_GRACE_SECONDS, 기본 30) + 서비스형 victim 은 PDB 범위 안에서만.
	checkpointGrace := controller.LoadPreemptionCheckpointGrace(os.Getenv)
	preemptionController.SetCheckpointGrace(checkpointGrace)
	log.Printf("[P6] preemption checkpoint grace: enabled=%v seconds=%d", checkpointGrace.Enabled, checkpointGrace.Seconds)
	// v2.13 item 7: 선점 효과 = 수혜 파드가 첫 퇴거 뒤 구간(PREEMPTION_EFFECT_WINDOW, 기본 180s) 안에 스케줄됐는지 +
	// 대상 노드 라이브 파드 목록 기준 실측 해제 요청량.
	preemptionController.SetPreemptionEffectJudge(operatorfacade.PreemptionEffect{
		Pods:   operatorfacade.KubePreemptionPods{Kube: k8sClient.Clientset()},
		Window: durationFromEnv("PREEMPTION_EFFECT_WINDOW", 0),
	})
	log.Println("Preemption controller initialized")

	// Initialize caching controller (글로벌 캐싱)
	cachingController := controller.NewCachingController(k8sClient, gluesysClient)
	cachingController.SetRollbackEnabled(rollbackSwitches.Caching)
	// v2.13 item 7: caching = KETI-local cache claim copy. Copy pod image CACHE_COPY_IMAGE (default python:3.11-slim, in the
	// offline bundle), timeout CACHE_COPY_TIMEOUT (default 30m); cache StorageClass from provisioning.tier_storage_classes.
	var cacheCopier controller.CacheCopyRunner = k8s.CacheCopier{Kube: k8sClient.Clientset(), Image: strings.TrimSpace(os.Getenv("CACHE_COPY_IMAGE")), Caps: workCaps}
	cachingController.SetCacheCopier(cacheCopier, appCfg.Provisioning.TierStorageClasses, durationFromEnv("CACHE_COPY_TIMEOUT", 0))
	log.Println("Caching controller initialized")

	// v2.13 bundle 1: caching/provisioning 효과에 워크로드 스토리지 판정(trace io-observer 스냅샷 storage_wait_ratio, 보고서 규칙)을
	// 덧붙여 DEGRADED 를 낼 수 있게 한다. 롤백 스위치가 켜진 operator 만 판정한다(꺼져 있으면 기존과 같음). 스냅샷 저장소는
	// MIGRATION_CLOSED_LOOP_ENABLED=true 일 때만 있고, 없으면 판정은 UNKNOWN(not measured) + 사유다.
	if rollbackSwitches.Caching || rollbackSwitches.Provisioning {
		storageEffect := operatorfacade.WorkloadStorageEffect{Report: operatorfacade.ReportRuleFromEnv(os.Getenv)}
		if lister, ok := snapshotRepo.(operatorfacade.TraceSnapshots); ok && lister != nil {
			storageEffect.Snapshots = lister
		}
		if rollbackSwitches.Caching {
			cachingController.SetWorkloadStorageEffectJudge(storageEffect)
		}
		if rollbackSwitches.Provisioning {
			provisioningController.SetWorkloadStorageEffectJudge(storageEffect)
		}
		log.Printf("[P6] caching/provisioning workload storage effect (storage_wait_ratio): caching=%v provisioning=%v snapshots=%v rule=%s",
			rollbackSwitches.Caching, rollbackSwitches.Provisioning, storageEffect.Snapshots != nil, reportRuleText(storageEffect.Report))
	}

	// Initialize ETRI integration service (in-memory repository + existing k8s client)
	etriRepo := etri.NewInMemoryRepository()
	etriSvc := etri.NewService(etriRepo, k8sClient)
	etriHTTPHandler := etri.NewHTTPHandler(etriSvc)
	log.Println("ETRI integration service initialized")

	// Initialize gRPC server for ETRI integration (port 50051)
	grpcPort := os.Getenv("GRPC_PORT")
	if grpcPort == "" {
		grpcPort = "50051"
	}
	lis, err := net.Listen("tcp", ":"+grpcPort)
	if err != nil {
		log.Fatalf("Failed to listen on gRPC port %s: %v", grpcPort, err)
	}
	grpcServer := grpc.NewServer()
	pb.RegisterEtriIntegrationServiceServer(grpcServer, etri.NewGRPCServer(etriSvc))
	log.Printf("ETRI gRPC server starting on port %s", grpcPort)

	// Initialize HTTP API handler
	var probeRunner *mountprobe.Runner
	apiHandler := apis.NewHandlerWithDiagnosis(migrationController, autoscalingController, loadbalancingController, provisioningController, preemptionController, cachingController, insightController, etriHTTPHandler, diagnosisService, actionFacade)
	// Task 4: P1(storage-snapshots)/P2(contexts) HTTP 엔드포인트가 동작하려면 저장소 주입이 필요하다.
	// MIGRATION_CLOSED_LOOP_ENABLED가 false면 snapshotRepo는 nil로 남아 핸들러가 503을 반환한다.
	apiHandler.SetSnapshotRepository(snapshotRepo)
	if reservationManager != nil {
		apiHandler.SetReservationLister(reservationManager)
	}
	// P1 인제스트 보강(v2.9): pvc_uid·volume_id·concurrent_job_count·kueue_wait_seconds·stage_transfer_bytes.
	if cmRepo, ok := snapshotRepo.(*operatorfacade.ConfigMapSnapshotRepository); ok && cmRepo != nil {
		enricher := &enrich.Enricher{Client: k8sClient.Clientset(), History: cmRepo.ListByTrace}
		if dyn, dynErr := dynamic.NewForConfig(k8sClient.RestConfig()); dynErr == nil {
			enricher.Dynamic = dyn
		} else {
			log.Printf("[P1] dynamic client unavailable (kueue_wait_seconds 미보강): %v", dynErr)
		}
		// v2.13.6: 이동 전 마운트 확인(확인 파드 1회) + 주기 확인(기본 24h).
		// 결과는 Insight Hub 의 mount_evidence 에만 기록한다 — 노드 라벨·annotation 을 쓰지 않는다.
		probeCfg := mountprobe.ConfigFromEnv()
		recordProbe := func(ctx context.Context, node string, obs []mountkey.Observation) error {
			if !mountkey.HubEnabled() {
				return nil
			}
			return mountkey.SubmitHubEvidence(ctx, mountkey.HubEndpoint(), node, obs)
		}
		if cs := k8sClient.Clientset(); cs != nil {
			apiHandler.SetMountProbe(func(ctx context.Context, node, key string) (string, string, string, string) {
				run := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffff)
				res := mountprobe.Probe(ctx, cs, probeCfg, node, key, run)
				log.Printf("[mount-probe] 요청 확인 node=%s key=%s result=%s pvc=%s reason=%s", node, key, res.Result, res.PVC, res.Reason)
				if err := recordProbe(ctx, node, []mountkey.Observation{{MountKey: key, Result: res.Result,
					Method: res.Method, Reason: res.Reason, TsUnixMs: time.Now().UnixMilli()}}); err != nil {
					log.Printf("[mount-probe] 허브 기록 실패(node=%s): %v", node, err)
				}
				return res.Result, res.Method, res.Reason, res.PVC
			})
			probeRunner = mountprobe.NewRunner(cs, probeCfg, recordProbe)
			probeRunner.Start()
		} else {
			log.Printf("[mount-probe] 쿠버네티스 클라이언트가 없어 마운트 확인을 쓰지 않는다")
		}

		// v2.13.7: 운영 설정 조회·검증·변경 API(INT-07).
		// 조회·검증은 항상 켜진다(읽기). 변경은 CONFIG_API_WRITE_ENABLED=true 와 변경 권한이 모두 있어야 한다.
		if cs := k8sClient.Clientset(); cs != nil {
			cfgBackend := &configapi.KubeBackend{Clientset: cs}
			if dyn, dynErr := dynamic.NewForConfig(k8sClient.RestConfig()); dynErr == nil {
				cfgBackend.Dynamic = dyn
			} else {
				log.Printf("[config-api] dynamic client unavailable (plugin-weights 조회는 code-default 로 보고): %v", dynErr)
			}
			cfgService := configapi.NewService(cfgBackend, os.Getenv)
			apiHandler.SetConfigService(cfgService)
			// 인증·인가는 쿠버네티스 TokenReview·SubjectAccessReview 다(자체 계정 없음).
			apiHandler.SetConfigAuthorizer(&configapi.KubeAuthorizer{Clientset: cs, Namespace: os.Getenv(configapi.EnvAuthNamespace)})
			log.Printf("[config-api] auth=kubernetes(TokenReview+SubjectAccessReview) write_enabled=%t",
				configapi.WriteEnabled(os.Getenv))
			// 변경은 저장소 쓰기 + 허브 이력이 둘 다 있어야 한다(이력 없는 변경 금지).
			hubRec := &configapi.HubRecorder{Endpoint: mountkey.HubEndpoint()}
			cfgService.SetWriter(&configapi.KubeWriter{Clientset: cs})
			cfgService.SetRecorder(hubRec)
			apiHandler.SetConfigHistory(hubRec.ChangeHistory)
			// 변경이 ConfigMap 에 반영되면 마운트 파일을 다시 읽어 재시작 없이 적용한다(검증 실패 시 이전 값 유지).
			cfgReloader := configapi.NewReloader(cfgService, configapi.DefaultReloadInterval)
			cfgReloader.Start(context.Background())
			log.Printf("[config-api] reload=on interval=%s hub=%s", configapi.DefaultReloadInterval, mountkey.HubEndpoint())
			for _, r := range cfgService.Resources() {
				log.Printf("[config-api] resource=%s module=%s kind=%s writable=%t protected=%q",
					r.Name, r.Module, r.Kind, r.Writable, r.Protected)
			}
		} else {
			log.Printf("[config-api] 쿠버네티스 클라이언트가 없어 설정 API 를 쓰지 않는다")
		}

		if tierSel, tierErr := newTierProvider(k8sClient); tierErr == nil {
			enricher.Tier = tier.ResolverAdapter{Reader: tierSel.Reader}
		} else {
			log.Printf("[tier] provider unavailable (티어 필드 미보강): %v", tierErr)
		}
		apiHandler.SetSnapshotEnricher(enricher)
		preview := operatorfacade.PreviewDeps{Snapshots: cmRepo, Nodes: operatorfacade.KubeMatchNodeSource{Client: k8sClient.Clientset()}}
		// v2.13: 연속 2회 롤백된 후보는 미리보기에서 뺀다(이동 이력은 ConfigMap 결과 저장소에서 읽는다).
		preview.Moves = operatorfacade.NewConfigMapActionResultStore(k8sClient.Clientset())
		if rules, err := metrics.LoadInefficiencyRules(configapi.EffectivePath(os.Getenv, configapi.ResInefficiencyRules)); err == nil {
			preview.Rules = &rules
		}
		if mapping, err := tier.LoadMapping(configapi.EffectivePath(os.Getenv, configapi.ResTierMapping)); err == nil {
			preview.Mapping = mapping
		}
		apiHandler.SetMatchPreview(preview.PreviewMatch)
	}
	if tierSel, tierErr := newTierProvider(k8sClient); tierErr == nil {
		apiHandler.SetTierProvider(tierSel.Reader, tierSel.Writer, tierHistory(k8sClient))
	} else {
		log.Printf("[tier] provider 설정 오류(티어 API 비활성): %v", tierErr)
	}
	// 설정 API 와 같은 경로를 본다(마운트된 ConfigMap 우선, 없으면 이미지 기본값).
	ineffPath := configapi.EffectivePath(os.Getenv, configapi.ResInefficiencyRules)
	if rules, rulesErr := metrics.LoadInefficiencyRules(ineffPath); rulesErr == nil {
		apiHandler.SetInefficiencyRules(&rules)
	} else {
		log.Printf("[P7] inefficiency rules unavailable (4대 원인 판정 API 비활성): %v", rulesErr)
	}
	apiHandler.SetContextStore(contextPersistence.Store)
	nodePush := nodeStorageState.Push{Token: strings.TrimSpace(os.Getenv(nodeStorageState.EnvPushToken))}
	if nodePush.Token != "" {
		pushDyn, pushErr := dynamic.NewForConfig(k8sClient.RestConfig())
		if pushErr != nil {
			log.Fatalf("[NODE-STORAGE] push dynamic client: %v", pushErr)
		}
		nodePush.Apply = nodeStorageState.DynamicApplier{Client: pushDyn}
		log.Printf("[NODE-STORAGE] push endpoint enabled (%s is set; token value is not logged)", nodeStorageState.EnvPushToken)
	} else {
		log.Printf("[NODE-STORAGE] push endpoint disabled (%s empty)", nodeStorageState.EnvPushToken)
	}
	apiHandler.SetNodeStoragePush(nodePush)
	router := apiHandler.SetupRoutes()

	log.Printf("HTTP server starting on port %s", port)
	log.Println("Available endpoints:")
	log.Println("  POST   /api/v1/migrations - Start new pod migration")
	log.Println("  GET    /api/v1/migrations/:id - Get migration details")
	log.Println("  GET    /api/v1/migrations/:id/status - Get migration status")
	log.Println("  GET    /api/v1/metrics - Get migration metrics")
	log.Println("  POST   /api/v1/autoscaling - Create autoscaler")
	log.Println("  GET    /api/v1/autoscaling/:id - Get autoscaler details")
	log.Println("  DELETE /api/v1/autoscaling/:id - Delete autoscaler")
	log.Println("  GET    /api/v1/autoscaling - List all autoscalers")
	log.Println("  GET    /api/v1/autoscaling/metrics - Get autoscaling metrics")
	log.Println("  POST   /api/v1/loadbalancing - Start loadbalancing job")
	log.Println("  GET    /api/v1/loadbalancing/:id - Get loadbalancing details")
	log.Println("  DELETE /api/v1/loadbalancing/:id - Cancel loadbalancing job")
	log.Println("  GET    /api/v1/loadbalancing - List all loadbalancing jobs")
	log.Println("  GET    /api/v1/loadbalancing/metrics - Get loadbalancing metrics")
	log.Println("  POST   /api/v1/provisioning - Create storage provisioning")
	log.Println("  GET    /api/v1/provisioning/:id - Get provisioning details")
	log.Println("  DELETE /api/v1/provisioning/:id - Delete provisioning")
	log.Println("  GET    /api/v1/provisioning - List all provisionings")
	log.Println("  GET    /api/v1/provisioning/recommend/:workload_type - Get storage recommendations")
	log.Println("  GET    /api/v1/provisioning/metrics - Get provisioning metrics")
	log.Println("  POST   /api/v1/preemption - Start pod preemption")
	log.Println("  GET    /api/v1/preemption/:id - Get preemption details")
	log.Println("  GET    /api/v1/preemption - List all preemption jobs")
	log.Println("  GET    /api/v1/preemption/metrics - Get preemption metrics")
	log.Println("  POST   /api/v1/caching - Create cache (글로벌 캐싱)")
	log.Println("  GET    /api/v1/caching/:id - Get cache details")
	log.Println("  DELETE /api/v1/caching/:id - Delete cache")
	log.Println("  GET    /api/v1/caching - List all caches")
	log.Println("  POST   /api/v1/caching/:id/evict - Evict cache data")
	log.Println("  POST   /api/v1/caching/:id/warmup - (not supported: the cache is the claim copy made at creation)")
	log.Println("  POST   /api/v1/caching/:id/migrate - Migrate cache tier")
	log.Println("  POST   /api/v1/caching/policy - Apply policy decision")
	log.Println("  GET    /api/v1/caching/metrics - Get caching metrics")
	log.Println("  POST   /api/v1/insight/report - Receive workload signature report")
	log.Println("  GET    /api/v1/insight/signatures - List all workload signatures")
	log.Println("  GET    /api/v1/insight/signatures/:namespace/:name - Get specific signature")
	log.Println("  GET    /api/v1/insight/metrics - Get insight metrics")
	log.Println("  GET    /health - Health check")

	// Setup graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Start HTTP server in goroutine
	go func() {
		if err := router.Run(":" + port); err != nil {
			log.Fatalf("Failed to start HTTP server: %v", err)
		}
	}()

	// Start gRPC server in goroutine
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
			log.Fatalf("Failed to start gRPC server: %v", err)
		}
	}()

	log.Printf("AI Storage Orchestrator is ready to handle HTTP and gRPC requests")

	// Wait for interrupt signal
	<-quit
	log.Println("Shutting down AI Storage Orchestrator...")
	probeRunner.Stop()
	grpcServer.GracefulStop()
	log.Println("Graceful shutdown completed")
}

func durationFromEnv(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func tierHistory(c *k8s.Client) *tier.ConfigMapHistory {
	ns := strings.TrimSpace(os.Getenv("TIER_HISTORY_NAMESPACE"))
	if ns == "" {
		ns = "keti"
	}
	return &tier.ConfigMapHistory{Client: c.Clientset(), Namespace: ns}
}

// newTierProvider는 TIER_PROVIDER(synthetic|gluesys|lustre 비상)·TIER_MOVER(disabled|annotation|api)로 판정·이동을 고른다.
// 매핑 파일(TIER_MAPPING_PATH, 기본 /configs/tier-mapping-v1.yaml)이 없으면 에러다.
func newTierProvider(c *k8s.Client) (tier.Selection, error) {
	path := strings.TrimSpace(os.Getenv("TIER_MAPPING_PATH"))
	if path == "" {
		path = "/configs/tier-mapping-v1.yaml"
	}
	m, err := tier.LoadMapping(path)
	if err != nil {
		return tier.Selection{}, err
	}
	return tier.Select(c.Clientset(), m, tierHistory(c), os.Getenv)
}

// envOr는 환경변수 값(공백 제거) 또는 기본값을 반환한다.
func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// reportRuleText 는 효과 판정 방식을 한 줄로 적는다(기동 로그).
func reportRuleText(r *operatorfacade.ReportRule) string {
	if r == nil {
		return "legacy(first full window, relief %p)"
	}
	return fmt.Sprintf("report(remeasure=%s samples=%d interval=%s improve>=%.0f%% degrade<=-%.0f%% ±2xSE min-samples=%d, control=other Ready nodes)",
		r.Remeasure, r.Samples, r.Interval, r.ImprovementMin*100, r.DegradeMin*100, r.MinSamples)
}
