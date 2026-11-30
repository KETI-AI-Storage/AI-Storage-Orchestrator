package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// v2.13 2PC: a same-rack fallback changes the real destination; the closed loop reports it.
func TestMigrationClosedLoopUsesReservedNodeAfterSameRackFallback(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready", TargetNode: "node-rack-peer"}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if result.MovedTo != "node-rack-peer" || result.Target.NodeName != "node-rack-peer" {
		t.Fatalf("moved_to=%q target=%q want the reserved node", result.MovedTo, result.Target.NodeName)
	}
}

func TestControllerMigrationRunnerReportsReservedNode(t *testing.T) {
	stub := &migrationControllerStub{response: &types.MigrationResponse{MigrationID: "m", Status: types.MigrationStatusCompleted,
		Details: &types.MigrationDetails{NewPodName: "p", ReservedNode: "w3"}}}
	obs, err := ControllerMigrationRunner{Controller: stub, Timeout: time.Second}.Observe(context.Background(), "m")
	if err != nil || obs.TargetNode != "w3" || obs.NewPodName != "p" {
		t.Fatalf("obs=%+v err=%v", obs, err)
	}
}
