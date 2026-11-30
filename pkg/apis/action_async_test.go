// Package apis는 Action API의 영속 비동기 접수를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-17
package apis

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/operatorfacade"
	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestActionPostPersistsPendingWithoutExecutingMigration(t *testing.T) {
	store := operatorfacade.NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	facade := operatorfacade.NewFacadeWithMigrationClosedLoop(operatorfacade.MigrationClosedLoop{Results: store})
	router := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, facade).SetupRoutes()
	plan := asyncTestPlan()
	payload, _ := json.Marshal(plan)

	request := httptest.NewRequest(http.MethodPost, "/api/v1/actions", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var result types.ActionResultV1
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || result.ActionID != plan.ActionID || result.Status != types.ActionResultPending {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	stored, err := store.GetResultByActionID(context.Background(), plan.ActionID)
	if err != nil || stored.Status != types.ActionResultPending {
		t.Fatalf("stored=%#v err=%v", stored, err)
	}
}

func TestDuplicateActionPostReturnsExistingPendingResult(t *testing.T) {
	store := operatorfacade.NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	facade := operatorfacade.NewFacadeWithMigrationClosedLoop(operatorfacade.MigrationClosedLoop{Results: store})
	router := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, facade).SetupRoutes()
	plan := asyncTestPlan()
	payload, _ := json.Marshal(plan)

	post := func() types.ActionResultV1 {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/actions", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		var result types.ActionResultV1
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := post()
	second := post()
	if second.Status != types.ActionResultPending || !second.StartedAt.Equal(first.StartedAt) {
		t.Fatalf("duplicate changed durable result: first=%#v second=%#v", first, second)
	}
}

func asyncTestPlan() types.ActionPlanV1 {
	return types.ActionPlanV1{
		APIVersion: types.ActionAPIVersionV1, ActionID: "action-async", ActionType: types.ActionTypeMigration,
		Target:  types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod-1", NodeName: "node-b"},
		TraceID: "trace-1", ContextID: "context-1", ContextRevision: 1, IdempotencyKey: "policy:pod:1",
		Parameters: map[string]interface{}{"source_node": "node-a", "pvc": "data", "target_uid": "pod-uid"},
	}
}
