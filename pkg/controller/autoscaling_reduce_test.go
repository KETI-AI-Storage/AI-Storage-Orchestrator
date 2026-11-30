package controller

import (
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// v2.13 보고서 진동 방지: 줄이는 방향 조치(scale-down)는 직전 스케일 뒤 최소 10분 유지, 해제 기준 사용률 60 % 이하.
func TestReduceAllowedHoldAndReleaseRule(t *testing.T) {
	now := time.Unix(100000, 0)
	recent := now.Add(-5 * time.Minute)
	old := now.Add(-11 * time.Minute)
	job := &AutoscalingJob{Request: &types.AutoscalingRequest{TargetCPU: 70}, Details: &types.AutoscalingDetails{LastScaleTime: &recent}}
	env := func(string) string { return "" }
	if ok, why := reduceAllowed(job, now, 30, 0, env); ok || !strings.Contains(why, "10m") {
		t.Fatalf("scaled 5 min ago: hold (%q)", why)
	}
	job.Details.LastScaleTime = &old
	if ok, why := reduceAllowed(job, now, 65, 0, env); ok || !strings.Contains(why, "60") {
		t.Fatalf("utilization 65 %% > 60 %%: no release (%q)", why)
	}
	if ok, why := reduceAllowed(job, now, 55, 0, env); !ok || !strings.Contains(why, "measured") {
		t.Fatalf("55 %% after 11 min: release on measured utilization (%q)", why)
	}
	job.Details.LastScaleTime = nil
	if ok, _ := reduceAllowed(job, now, 40, 0, env); !ok {
		t.Fatal("never scaled: no hold")
	}
	// 예측 스위치를 켜도 예측 입력이 없으면 실측으로 판단하고 그 사실을 남긴다
	on := func(k string) string {
		if k == "AUTOSCALING_RELEASE_USE_PREDICTION" {
			return "true"
		}
		return ""
	}
	if ok, why := reduceAllowed(job, now, 40, 0, on); !ok || !strings.Contains(why, "prediction unavailable") {
		t.Fatalf("prediction switch on, no input: measured fallback (%q)", why)
	}
	// 메모리 목표만 있는 경우 메모리 사용률로
	job.Request = &types.AutoscalingRequest{TargetMemory: 70}
	if ok, _ := reduceAllowed(job, now, 10, 80, env); ok {
		t.Fatal("memory 80 %% > 60 %%: no release")
	}
}
