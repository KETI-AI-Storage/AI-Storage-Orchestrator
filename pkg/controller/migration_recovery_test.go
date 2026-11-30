// Package controller는 MigrationController job의 ConfigMap 영속화와 재시작 재개를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-11
package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

type recordingMigrationResultSink struct {
	calls       int
	actionID    string
	migrationID string
	status      types.MigrationStatus
	message     string
}

func (s *recordingMigrationResultSink) ReconcileMigrationResult(_ context.Context, actionID, migrationID string, status types.MigrationStatus, message string, _ string) error {
	s.calls++
	s.actionID = actionID
	s.migrationID = migrationID
	s.status = status
	s.message = message
	return nil
}

// TestConfigMapMigrationJobStoreRestoresRecord는 저장소 재생성 후 job 조회를 검증한다.
func TestConfigMapMigrationJobStoreRestoresRecord(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(client)
	record := recoveredMigrationRecord("migration-persisted", types.MigrationStatusCompleted)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	recreated := NewConfigMapMigrationJobStore(client)
	loaded, err := recreated.Get(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ID != record.ID || loaded.Status != types.MigrationStatusCompleted || loaded.Request.TargetNode != "node-target" {
		t.Fatalf("unexpected restored migration record: %#v", loaded)
	}
	listed, err := recreated.List(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list result=%#v err=%v", listed, err)
	}
}

// TestConfigMapMigrationJobStoreRestoresActionState는 Action 식별자와 결과 상태의 영속화를 검증한다.
func TestConfigMapMigrationJobStoreRestoresActionState(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(client)
	record := recoveredMigrationRecord("migration-action-state", types.MigrationStatusRunning)
	record.TargetRef = &MigrationTargetReference{Kind: "Pod", Namespace: "ml", Name: "pod-1", UID: k8stypes.UID("pod-uid-1")}
	record.TraceID = "trace-1"
	record.ActionID = "action-1"
	record.IdempotencyKey = "idempotency-1"
	record.ActionStatus = types.ActionResultRunning
	record.BeforeSnapshotRef = "before@1"
	record.AfterSnapshotRef = "after@1"
	record.CooldownKey = "ml:pod-1:tier-mismatch"
	record.CooldownUntil = time.Now().UTC().Add(time.Minute)
	record.Outbox = []types.ActionOutboxEntry{{EventID: "action-1:policy-feedback", Status: "retry", Attempts: 2}}
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewConfigMapMigrationJobStore(client).Get(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TargetRef == nil || loaded.TargetRef.UID != record.TargetRef.UID || loaded.TraceID != record.TraceID || loaded.ActionID != record.ActionID || loaded.IdempotencyKey != record.IdempotencyKey || loaded.BeforeSnapshotRef != record.BeforeSnapshotRef || loaded.AfterSnapshotRef != record.AfterSnapshotRef || loaded.CooldownKey != record.CooldownKey || len(loaded.Outbox) != 1 || loaded.Outbox[0].Status != "retry" {
		t.Fatalf("migration action state was not restored: %#v", loaded)
	}
}

// TestCaptureMigrationTargetReferenceUsesJobUID는 Job 소유 Pod의 영속 대상이 Job UID인지 검증한다.
func TestCaptureMigrationTargetReferenceUsesJobUID(t *testing.T) {
	controllerOwner := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-job", Namespace: "ml", UID: k8stypes.UID("pod-uid"), OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "job-1", UID: k8stypes.UID("job-uid"), Controller: &controllerOwner}}}}
	clientset := k8sfake.NewSimpleClientset(pod)
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	reference, err := migrationController.captureMigrationTargetReference(&types.MigrationRequest{PodName: pod.Name, PodNamespace: pod.Namespace})
	if err != nil || reference.Kind != "Job" || reference.Name != "job-1" || reference.UID != k8stypes.UID("job-uid") {
		t.Fatalf("unexpected Job target reference: %#v err=%v", reference, err)
	}
}

// TestStartMigrationPersistsRejectedJobForRestartLookup은 거부 결과의 재시작 조회를 검증한다.
func TestStartMigrationPersistsRejectedJobForRestartLookup(t *testing.T) {
	ctx := context.Background()
	controllerOwner := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "pod-owned",
		Namespace: "ml",
		UID:       k8stypes.UID("pod-owned-uid"),
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
			Name:       "trainer-rs",
			Controller: &controllerOwner,
		}},
	}}
	clientset := k8sfake.NewSimpleClientset(pod)
	store := NewConfigMapMigrationJobStore(clientset)
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	plan := &types.ActionPlanV1{ActionID: "action-rejected", TraceID: "trace-rejected", IdempotencyKey: "idempotency-rejected", BeforeSnapshotRef: "before-rejected@1"}
	response, err := migrationController.StartMigrationForAction(&types.MigrationRequest{PodName: pod.Name, PodNamespace: pod.Namespace, TargetNode: "node-target"}, plan)
	if err != nil || response.Status != types.MigrationStatusRejected {
		t.Fatalf("rejected migration response=%#v err=%v", response, err)
	}

	recreated := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	recreated.SetMigrationJobStore(NewConfigMapMigrationJobStore(clientset))
	if err := recreated.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	restored, err := recreated.GetMigrationStatus(response.MigrationID)
	if err != nil || restored.Status != types.MigrationStatusRejected {
		t.Fatalf("rejected migration was not restored: %#v err=%v", restored, err)
	}
	record, err := NewConfigMapMigrationJobStore(clientset).Get(ctx, response.MigrationID)
	if err != nil || record.ActionID != plan.ActionID || record.TraceID != plan.TraceID || record.IdempotencyKey != plan.IdempotencyKey || record.BeforeSnapshotRef != plan.BeforeSnapshotRef || record.TargetRef == nil || record.TargetRef.UID != pod.UID {
		t.Fatalf("rejected action metadata was not persisted: %#v err=%v", record, err)
	}
}

// TestMigrationControllerRecoversCompletedPipelineWithoutDuplicatePod은 완료 단계 재실행을 방지한다.
func TestMigrationControllerRecoversCompletedPipelineWithoutDuplicatePod(t *testing.T) {
	ctx := context.Background()
	original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "ml", UID: k8stypes.UID("pod-1-uid")}}
	clientset := k8sfake.NewSimpleClientset(original)
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-completed-stage", types.MigrationStatusRunning)
	record.TargetRef = &MigrationTargetReference{Kind: "Pod", Namespace: "ml", Name: original.Name, UID: original.UID}
	record.Details.StageHistory = []types.StageTransition{{Stage: stageOutput, Status: "completed", FinishedAt: time.Now()}}
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}

	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.postMetricWait = 0
	migrationController.SetMigrationJobStore(NewConfigMapMigrationJobStore(clientset))
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	waitForMigrationStatus(t, migrationController, record.ID, types.MigrationStatusCompleted)

	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 0 {
		t.Fatalf("completed pipeline recovery created an unexpected pod: %#v", pods.Items)
	}

	recreated := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	recreated.SetMigrationJobStore(NewConfigMapMigrationJobStore(clientset))
	if err := recreated.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	response, err := recreated.GetMigrationStatus(record.ID)
	if err != nil || response.Status != types.MigrationStatusCompleted {
		t.Fatalf("terminal state was not restored: response=%#v err=%v", response, err)
	}
}

// TestConfigMapMigrationJobStoreDoesNotRegressTerminalState는 늦은 running 저장이 종료 결과를 덮지 못하는지 검증한다.
func TestConfigMapMigrationJobStoreDoesNotRegressTerminalState(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	terminal := recoveredMigrationRecord("migration-terminal", types.MigrationStatusCompleted)
	terminal.AfterSnapshotRef = "after@1"
	terminal.Outbox = []types.ActionOutboxEntry{{EventID: "feedback", Status: "delivered", Attempts: 1}}
	if err := store.Put(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	staleRunning := recoveredMigrationRecord(terminal.ID, types.MigrationStatusRunning)
	staleRunning.Outbox = []types.ActionOutboxEntry{{EventID: "feedback", Status: "pending"}}
	if err := store.Put(ctx, staleRunning); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Get(ctx, terminal.ID)
	if err != nil || loaded.Status != types.MigrationStatusCompleted || loaded.AfterSnapshotRef != terminal.AfterSnapshotRef || len(loaded.Outbox) != 1 || loaded.Outbox[0].Status != "delivered" {
		t.Fatalf("terminal migration regressed: record=%#v err=%v", loaded, err)
	}
}

// TestLegacyStagePodMatchesRequiresActionAndTargetUID는 legacy Pod가 동일 실행에만 재사용되는지 검증한다.
func TestLegacyStagePodMatchesRequiresActionAndTargetUID(t *testing.T) {
	job := &MigrationJob{Request: &types.MigrationRequest{PodName: "source", TargetNode: "node-target"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{"migration.ai-storage/original-pod": "source", "migration.ai-storage/target-node": "node-target"},
		Annotations: map[string]string{
			"ai-storage.keti/stage":           stageOutput,
			"migration.ai-storage/action-id":  "action-1",
			"migration.ai-storage/target-uid": "target-uid-1",
		},
	}}
	if !legacyStagePodMatches(pod, job, "action-1", "target-uid-1", stageOutput) {
		t.Fatal("matching legacy stage Pod was rejected")
	}
	if legacyStagePodMatches(pod, job, "action-2", "target-uid-1", stageOutput) || legacyStagePodMatches(pod, job, "action-1", "target-uid-2", stageOutput) {
		t.Fatal("legacy stage Pod with different action or target UID was reused")
	}
}

// TestMigrationControllerReusesRecoveredStagePod은 실행 중이던 stage Pod를 중복 생성하지 않는지 검증한다.
func TestMigrationControllerReusesRecoveredStagePod(t *testing.T) {
	ctx := context.Background()
	original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "ml", UID: k8stypes.UID("pod-uid-1")}}
	recoveredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1-migrated-existing",
			Namespace: "ml",
			Labels:    map[string]string{"migration.ai-storage/job": "true"},
			Annotations: map[string]string{
				"migration.ai-storage/id":         "migration-running-stage",
				"migration.ai-storage/action-id":  "action-running-stage",
				"migration.ai-storage/target-uid": "pod-uid-1",
				"ai-storage.keti/stage":           stageOutput,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
	clientset := k8sfake.NewSimpleClientset(original, recoveredPod)
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-running-stage", types.MigrationStatusRunning)
	record.ActionID = "action-running-stage"
	record.TargetRef = &MigrationTargetReference{Kind: "Pod", Namespace: "ml", Name: original.Name, UID: original.UID}
	record.Details.CurrentStage = stageOutput
	record.Details.NewPodName = recoveredPod.Name
	record.Details.StageHistory = []types.StageTransition{{Stage: stageOutput, Status: "started", StartedAt: time.Now()}}
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}

	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.postMetricWait = 0
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	waitForMigrationStatus(t, migrationController, record.ID, types.MigrationStatusCompleted)

	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != recoveredPod.Name {
		t.Fatalf("recovery duplicated the stage pod: %#v", pods.Items)
	}
}

// TestMigrationControllerRecoversFailedStagePod는 기존 stage Pod 실패를 재생성 없이 종료 처리하는지 검증한다.
func TestMigrationControllerRecoversFailedStagePod(t *testing.T) {
	ctx := context.Background()
	original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-failed", Namespace: "ml", UID: k8stypes.UID("pod-failed-uid")}}
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-failed-migrated-existing",
			Namespace: "ml",
			Labels:    map[string]string{"migration.ai-storage/job": "true"},
			Annotations: map[string]string{
				"migration.ai-storage/id":         "migration-failed-stage",
				"migration.ai-storage/action-id":  "action-failed-stage",
				"migration.ai-storage/target-uid": "pod-failed-uid",
				"ai-storage.keti/stage":           stageOutput,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error", Message: "stage failed"},
	}
	clientset := k8sfake.NewSimpleClientset(original, failedPod)
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-failed-stage", types.MigrationStatusRunning)
	record.Request.PodName = original.Name
	record.ActionID = "action-failed-stage"
	record.TargetRef = &MigrationTargetReference{Kind: "Pod", Namespace: "ml", Name: original.Name, UID: original.UID}
	record.Details.CurrentStage = stageOutput
	record.Details.NewPodName = failedPod.Name
	record.Details.StageHistory = []types.StageTransition{{Stage: stageOutput, Status: "started", StartedAt: time.Now()}}
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	waitForMigrationStatus(t, migrationController, record.ID, types.MigrationStatusFailed)
	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 2 {
		t.Fatalf("failed stage recovery recreated a pod: pods=%#v err=%v", pods.Items, err)
	}
	loaded, err := NewConfigMapMigrationJobStore(clientset).Get(ctx, record.ID)
	if err != nil || loaded.Status != types.MigrationStatusFailed || loaded.Details.ErrorMessage == "" {
		t.Fatalf("failed stage state was not persisted: %#v err=%v", loaded, err)
	}
}

// TestMigrationControllerRejectsReusedPodNameWithDifferentUID는 이름이 같은 교체 Pod의 재사용을 막는다.
func TestMigrationControllerRejectsReusedPodNameWithDifferentUID(t *testing.T) {
	ctx := context.Background()
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-replaced", Namespace: "ml", UID: k8stypes.UID("new-pod-uid")}}
	clientset := k8sfake.NewSimpleClientset(replacement)
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-replaced-pod", types.MigrationStatusRunning)
	record.Request.PodName = replacement.Name
	record.TargetRef = &MigrationTargetReference{Kind: "Pod", Namespace: "ml", Name: replacement.Name, UID: k8stypes.UID("old-pod-uid")}
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	waitForMigrationStatus(t, migrationController, record.ID, types.MigrationStatusFailed)
	loaded, err := NewConfigMapMigrationJobStore(clientset).Get(ctx, record.ID)
	if err != nil || loaded.Details == nil || !strings.Contains(loaded.Details.ErrorMessage, "Pod UID changed") {
		t.Fatalf("replacement Pod UID was not rejected: %#v err=%v", loaded, err)
	}
	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 1 || pods.Items[0].UID != replacement.UID {
		t.Fatalf("replacement Pod was changed: %#v err=%v", pods.Items, err)
	}
}

// TestMigrationControllerExpiresStaleRecoveredJob은 전체 deadline이 지난 job을 실패 처리하는지 검증한다.
func TestMigrationControllerExpiresStaleRecoveredJob(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-expired", types.MigrationStatusRunning)
	record.Request.Timeout = 1
	record.StartTime = time.Now().Add(-2 * time.Second)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	response, err := migrationController.GetMigrationStatus(record.ID)
	if err != nil || response.Status != types.MigrationStatusFailed || response.Details == nil || response.Details.ErrorMessage != "migration recovery deadline exceeded" {
		t.Fatalf("expired recovery result=%#v err=%v", response, err)
	}
	loaded, err := NewConfigMapMigrationJobStore(clientset).Get(ctx, record.ID)
	if err != nil || loaded.Status != types.MigrationStatusFailed {
		t.Fatalf("expired status was not persisted: %#v err=%v", loaded, err)
	}
}

// TestMigrationControllerRecoveryNotifiesActionResultSink는 복구 timeout이 공통 결과 경로로 전달되는지 검증한다.
func TestMigrationControllerRecoveryNotifiesActionResultSink(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-action-timeout", types.MigrationStatusRunning)
	record.ActionID = "action-timeout"
	record.Request.Timeout = 1
	record.StartTime = time.Now().Add(-2 * time.Second)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	sink := &recordingMigrationResultSink{}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	migrationController.SetMigrationResultSink(sink)
	if err := migrationController.RecoverMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	if sink.calls != 1 || sink.actionID != record.ActionID || sink.migrationID != record.ID || sink.status != types.MigrationStatusFailed || sink.message != "migration recovery deadline exceeded" {
		t.Fatalf("unexpected result sink notification: %#v", sink)
	}
}

// TestRestoreMigrationStateDoesNotResumeExecution은 feature flag 비활성 복원이 부작용을 만들지 않는지 검증한다.
func TestRestoreMigrationStateDoesNotResumeExecution(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-restore-only", types.MigrationStatusRunning)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RestoreMigrationState(ctx); err != nil {
		t.Fatal(err)
	}
	response, err := migrationController.GetMigrationStatus(record.ID)
	if err != nil || response.Status != types.MigrationStatusRunning || len(migrationController.concurrencyCh) != 0 {
		t.Fatalf("restore-only path resumed execution: response=%#v active=%d err=%v", response, len(migrationController.concurrencyCh), err)
	}
	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 0 {
		t.Fatalf("restore-only path changed Kubernetes resources: pods=%#v err=%v", pods.Items, err)
	}
}

// TestRestoredRunningMigrationIsReused는 재시작 후 동일 Pod 요청이 기존 job을 반환하는지 검증한다.
func TestRestoredRunningMigrationIsReused(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "ml"}}
	clientset := k8sfake.NewSimpleClientset(pod)
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-idempotent", types.MigrationStatusRunning)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}

	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RestoreMigrationState(ctx); err != nil {
		t.Fatal(err)
	}
	response, err := migrationController.StartMigration(&types.MigrationRequest{
		PodName:      record.Request.PodName,
		PodNamespace: record.Request.PodNamespace,
		TargetNode:   record.Request.TargetNode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.MigrationID != record.ID || response.Status != types.MigrationStatusRunning {
		t.Fatalf("restored migration was not reused: %#v", response)
	}
	if len(migrationController.concurrencyCh) != 0 {
		t.Fatalf("duplicate request started execution: active=%d", len(migrationController.concurrencyCh))
	}
}

// TestPersistedActionMigrationIsReusedBeforePodLookup은 원본 Pod가 없어도 action_id 중복을 억제하는지 검증한다.
func TestPersistedActionMigrationIsReusedBeforePodLookup(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-action-duplicate", types.MigrationStatusRunning)
	record.ActionID = "action-duplicate"
	record.IdempotencyKey = "idempotency-duplicate"
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	plan := &types.ActionPlanV1{ActionID: record.ActionID, IdempotencyKey: record.IdempotencyKey}
	response, err := migrationController.StartMigrationForAction(&types.MigrationRequest{PodName: "pod-1", PodNamespace: "ml", TargetNode: "node-target"}, plan)
	if err != nil || response.MigrationID != record.ID {
		t.Fatalf("persisted action migration was not reused: response=%#v err=%v", response, err)
	}
	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 0 {
		t.Fatalf("duplicate action attempted Kubernetes work: pods=%#v err=%v", pods.Items, err)
	}
}

// TestRecordActionResultPersistsOutboxState는 ActionResult mirror가 재시작 후 복구되는지 검증한다.
func TestRecordActionResultPersistsOutboxState(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	store := NewConfigMapMigrationJobStore(clientset)
	record := recoveredMigrationRecord("migration-result-mirror", types.MigrationStatusCompleted)
	if err := store.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(store)
	if err := migrationController.RestoreMigrationState(ctx); err != nil {
		t.Fatal(err)
	}
	result := &types.ActionResultV1{ActionID: "action-result", TraceID: "trace-result", IdempotencyKey: "idempotency-result", Status: types.ActionResultSucceeded, BeforeSnapshotRef: "before@1", AfterSnapshotRef: "after@1", CooldownKey: "cooldown", CooldownUntil: time.Now().UTC().Add(time.Minute), Outbox: []types.ActionOutboxEntry{{EventID: "event-1", Status: "delivered", Attempts: 1}}}
	if err := migrationController.RecordActionResult(ctx, record.ID, result); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewConfigMapMigrationJobStore(clientset).Get(ctx, record.ID)
	if err != nil || loaded.ActionStatus != types.ActionResultSucceeded || loaded.AfterSnapshotRef != "after@1" || len(loaded.Outbox) != 1 || loaded.Outbox[0].Status != "delivered" {
		t.Fatalf("mirrored ActionResult was not persisted: %#v err=%v", loaded, err)
	}
}

// TestRecoveredMigrationReusesCheckpointPVC는 재시작 중 동일 PVC를 다시 만들지 않는지 검증한다.
func TestRecoveredMigrationReusesCheckpointPVC(t *testing.T) {
	ctx := context.Background()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-pod-1-fixed", Namespace: "ml"}}
	clientset := k8sfake.NewSimpleClientset(pvc)
	migrationController := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	job := &MigrationJob{
		ID:      "migration-fixed",
		Request: &types.MigrationRequest{PodName: "pod-1", PodNamespace: "ml", PreservePV: true},
		Details: &types.MigrationDetails{},
		ctx:     ctx,
	}
	name, err := migrationController.createCheckpoint(job)
	if err != nil || name != pvc.Name {
		t.Fatalf("checkpoint PVC was not reused: name=%s err=%v", name, err)
	}
	items, err := clientset.CoreV1().PersistentVolumeClaims("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(items.Items) != 1 {
		t.Fatalf("checkpoint PVC was duplicated: items=%#v err=%v", items.Items, err)
	}
}

func recoveredMigrationRecord(id string, status types.MigrationStatus) *MigrationJobRecord {
	now := time.Now().UTC()
	return &MigrationJobRecord{
		ID: id,
		Request: &types.MigrationRequest{
			PodName:      "pod-1",
			PodNamespace: "ml",
			SourceNode:   "node-source",
			TargetNode:   "node-target",
			Stage:        stageOutput,
			Timeout:      60,
		},
		Status:    status,
		StartTime: now,
		UpdatedAt: now,
		Details: &types.MigrationDetails{
			StartTime:       now,
			ContainerStates: []types.ContainerState{{Name: "worker", State: "running", ShouldMigrate: true}},
		},
	}
}

func waitForMigrationStatus(t *testing.T, migrationController *MigrationController, migrationID string, expected types.MigrationStatus) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		response, err := migrationController.GetMigrationStatus(migrationID)
		if err == nil && response.Status == expected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	response, err := migrationController.GetMigrationStatus(migrationID)
	t.Fatalf("status did not become %s: response=%#v err=%v", expected, response, err)
}
