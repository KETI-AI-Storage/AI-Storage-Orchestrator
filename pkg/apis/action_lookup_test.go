// Package apis는 영속 ActionPlan과 ActionResult 조회 API를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-08
package apis

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/operatorfacade"
	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestActionLookupAPIs(t *testing.T) {
	store := operatorfacade.NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	plan := &types.ActionPlanV1{
		APIVersion:      types.ActionAPIVersionV1,
		ActionID:        "action-lookup",
		ActionType:      types.ActionTypeMigration,
		Target:          types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod-1", NodeName: "node-target"},
		TraceID:         "trace-1",
		ContextID:       "context-1",
		ContextRevision: 1,
		IdempotencyKey:  "idempotency-lookup",
	}
	if err := store.PutPlan(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: plan.ActionID, ActionType: plan.ActionType, Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision, IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultSucceeded}); err != nil {
		t.Fatal(err)
	}
	facade := operatorfacade.NewFacadeWithMigrationClosedLoop(operatorfacade.MigrationClosedLoop{Results: store})
	router := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, facade).SetupRoutes()

	for name, test := range map[string]struct {
		path       string
		resultKind string
	}{
		"plan by action id":         {path: "/api/v1/actions/action-lookup", resultKind: "plan"},
		"plan by idempotency key":   {path: "/api/v1/actions/idempotency/idempotency-lookup/plan", resultKind: "plan"},
		"result by action id":       {path: "/api/v1/actions/action-lookup/result", resultKind: "result"},
		"result by idempotency key": {path: "/api/v1/actions/idempotency/idempotency-lookup", resultKind: "result"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if test.resultKind == "plan" {
				var decoded types.ActionPlanV1
				if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil || decoded.ActionID != plan.ActionID {
					t.Fatalf("unexpected plan response %#v err=%v", decoded, err)
				}
				return
			}
			var decoded types.ActionResultV1
			if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil || decoded.ActionID != plan.ActionID || decoded.Status != types.ActionResultSucceeded {
				t.Fatalf("unexpected result response %#v err=%v", decoded, err)
			}
		})
	}
}
