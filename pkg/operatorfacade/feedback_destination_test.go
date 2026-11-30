// Package operatorfacade: endpoint 가 설정되지 않은 피드백 목적지는 outbox 를 만들지 않는다(dead-letter 방지).
package operatorfacade

import (
	"context"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

func feedbackMap(t *testing.T, result *types.ActionResultV1) map[string]interface{} {
	t.Helper()
	raw, ok := result.Result["feedback"]
	if !ok {
		return nil
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		t.Fatalf("result.feedback has unexpected type %T", raw)
	}
	return m
}

func TestUnconfiguredFeedbackDestinationsRecordedNotQueued(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Terminal: true, Evidence: "failed"}})
	service.FeedbackEndpoints = FeedbackEndpoints{"insight-feedback": "", "policy-feedback": "  "}
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil || !executedTerminal(result.Status) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(result.Outbox) != 0 {
		t.Fatalf("no outbox entry may be created for unconfigured destinations: %+v", result.Outbox)
	}
	fb := feedbackMap(t, result)
	if fb["insight-feedback"] != "not_configured" || fb["policy-feedback"] != "not_configured" {
		t.Fatalf("result.feedback must record not_configured per destination: %#v", result.Result)
	}
}

func TestConfiguredFeedbackDestinationKeepsOutbox(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Terminal: true, Evidence: "failed"}})
	service.FeedbackEndpoints = FeedbackEndpoints{"insight-feedback": "http://receiver.example:8080/feedback"}
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Outbox) != 1 || result.Outbox[0].Destination != "insight-feedback" || result.Outbox[0].Status != "pending" || result.Outbox[0].MaxAttempts != 5 {
		t.Fatalf("configured destination must keep its outbox entry: %+v", result.Outbox)
	}
	fb := feedbackMap(t, result)
	if fb["policy-feedback"] != "not_configured" {
		t.Fatalf("unconfigured policy-feedback must be recorded: %#v", result.Result)
	}
	if _, ok := fb["insight-feedback"]; ok {
		t.Fatalf("configured destination must not be marked: %#v", fb)
	}
}

// FeedbackEndpoints 를 주입하지 않은 경우(nil)는 기존 동작(두 목적지 outbox)을 유지한다.
func TestNilFeedbackEndpointsKeepsLegacyOutbox(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Terminal: true, Evidence: "failed"}})
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Outbox) != 2 {
		t.Fatalf("legacy outbox: %+v", result.Outbox)
	}
}

func TestFeedbackEndpointsConfigured(t *testing.T) {
	e := FeedbackEndpoints{"a": "http://x", "b": " "}
	if !e.Configured("a") || e.Configured("b") || e.Configured("c") {
		t.Fatalf("Configured mismatch: %#v", e)
	}
}
