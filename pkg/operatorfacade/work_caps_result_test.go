package operatorfacade

import (
	"context"
	"reflect"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// v2.13 bundle 3 item 5: 이동 작업 상한 기록은 Controller 응답(details.work_caps) → Observe → ActionResult.result["work_caps"].
func TestWorkCapsFlowIntoActionResult(t *testing.T) {
	rec := &types.WorkCapsRecord{Enabled: true, CPULimit: "500m", AppliedTo: []string{}, BandwidthLayers: map[string]string{"tool": "unavailable(x)"}}
	for _, status := range []types.MigrationStatus{types.MigrationStatusCompleted, types.MigrationStatusFailed} {
		stub := &migrationControllerStub{response: &types.MigrationResponse{Status: status, Details: &types.MigrationDetails{WorkCaps: rec}}}
		obs, err := ControllerMigrationRunner{Controller: stub}.Observe(context.Background(), "m")
		if err != nil || !reflect.DeepEqual(obs.WorkCaps, rec) {
			t.Fatalf("%s: observation work caps %+v %v", status, obs.WorkCaps, err)
		}
	}

	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready", WorkCaps: rec}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := result.Result["work_caps"].(*types.WorkCapsRecord); !ok || !reflect.DeepEqual(got, rec) {
		t.Fatalf("result.work_caps = %#v", result.Result["work_caps"])
	}

	// 꺼져 있으면(nil) result 에 키가 없다 — 기존 결과와 같다.
	off := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready"}}
	service, _ = testClosedLoop(t, true, closedLoopMetricReader{}, off)
	result, err = service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.Result["work_caps"]; ok {
		t.Fatalf("work_caps present with caps off: %#v", result.Result)
	}
}
