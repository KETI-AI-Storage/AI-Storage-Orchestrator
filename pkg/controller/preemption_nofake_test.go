package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

type evictFailK8s struct{ MockK8sClient }

func (e *evictFailK8s) EvictPod(ctx context.Context, namespace, name string, gracePeriodSeconds int64) error {
	return errors.New("eviction refused")
}

func newPreemptJob(rt, amount string) *PreemptionJob {
	return &PreemptionJob{
		ID:      "preempt-test",
		Request: &types.PreemptionRequest{NodeName: "n1", ResourceType: rt, TargetAmount: amount},
		Details: &types.PreemptionDetails{},
	}
}

func selected() []types.PreemptionCandidate {
	return []types.PreemptionCandidate{
		{PodName: "a", PodNamespace: "ns", ResourceRequests: types.ResourceAmount{CPU: "500m", Memory: "1Gi", StorageReadMBps: 40}},
		{PodName: "b", PodNamespace: "ns", ResourceRequests: types.ResourceAmount{CPU: "1500m", Memory: "1Gi"}},
	}
}

// 모든 퇴거가 실패하면 작업은 Completed 가 아니라 실패여야 한다.
func TestExecutePreemptionAllEvictionsFailedReturnsError(t *testing.T) {
	pc := NewPreemptionController(&evictFailK8s{})
	job := newPreemptJob("cpu", "1")
	if err := pc.executePreemption(job, selected()); err == nil {
		t.Fatalf("expected error when every eviction failed")
	}
}

// 해제량은 요청량(requests)이라고 이름 붙여 보고하고, 실측 해제량은 효과 판정 전까지 unavailable(사유)이다.
func TestExecutePreemptionReportsRequestsReleasedAndMeasuredUnavailable(t *testing.T) {
	pc := NewPreemptionController(new(MockK8sClient))
	job := newPreemptJob("cpu", "1")
	if err := pc.executePreemption(job, selected()); err != nil {
		t.Fatal(err)
	}
	if pc.parseCPU(job.Details.RequestsReleased.CPU) != 2000 {
		t.Fatalf("requests_released cpu = %q", job.Details.RequestsReleased.CPU)
	}
	if job.Details.RequestsReleased.StorageReadMBps != 0 {
		t.Fatalf("storage throughput must not be reported as released: %d", job.Details.RequestsReleased.StorageReadMBps)
	}
	if job.Details.MeasuredFreed.Availability != "unavailable" || job.Details.MeasuredFreed.Reason == "" {
		t.Fatalf("measured freed must be unavailable with reason: %+v", job.Details.MeasuredFreed)
	}
	b, _ := json.Marshal(job.Details)
	if strings.Contains(string(b), "resource_freed") {
		t.Fatalf("json still has resource_freed: %s", b)
	}
	if job.Details.PreemptedPods[0].RequestsReleased.StorageReadMBps != 0 {
		t.Fatalf("per-pod storage released must be empty")
	}
}

// 스토리지 목표는 측정하지 않으므로 달성으로 판정하지 않는다.
func TestCheckTargetAchievedStorageIsNotClaimed(t *testing.T) {
	pc := NewPreemptionController(new(MockK8sClient))
	job := newPreemptJob("storage", "0")
	ok, basis := pc.checkTargetAchieved(job.Request, types.MeasuredFreedRequests{Availability: "available", CPUMilli: 9000})
	if ok {
		t.Fatalf("storage target must not be claimed as achieved")
	}
	if basis == "" {
		t.Fatalf("target basis must be recorded")
	}
	// measured freed unavailable -> never achieved, reason kept
	if ok, basis := pc.checkTargetAchieved(newPreemptJob("cpu", "1").Request, types.MeasuredFreedRequests{Availability: "unavailable", Reason: "x"}); ok || basis != "unavailable: x" {
		t.Fatalf("unavailable freed: %v %q", ok, basis)
	}
}
