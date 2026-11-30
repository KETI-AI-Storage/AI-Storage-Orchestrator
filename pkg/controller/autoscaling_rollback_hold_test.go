package controller

import (
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/mock"
)

// v2.13 bundle 1: scale-up 롤백(replicas_before 복원) 뒤 같은 워크로드를 바로 다시 늘리지 않는다 —
// 보고서 "줄이는 조치 최소 유지 10분"과 같은 길이(reducingHold)로 확장을 보류하고 사유를 남긴다.
func TestScalingRollbackHoldsReExpansion(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil).Once()
	k.On("GetWorkloadReplicas", mock.Anything, "ns", "w", "deployment").Return(int32(3), nil)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1)).Return(nil) // 롤백(만료 뒤 재확장도 DEGRADED → 다시 롤백)
	buf := captureLog(t)
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(degradedScalingJudge{effect: types.EffectDegraded})
	ac.SetRollbackEnabled(true)
	job := newScalingJob(t, ac)
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("scale must be applied")
	}
	resp := waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	if resp.Details.Effect.RollbackStatus != string(types.ActionResultRolledBack) {
		t.Fatalf("rollback must have happened: %+v", resp.Details.Effect)
	}
	h := resp.Details.RollbackHold
	if h == nil || h.Direction != ScalingHoldScaleUp || !strings.Contains(h.Reason, "rolled back") || !strings.Contains(h.Reason, "10m") {
		t.Fatalf("rollback hold must be recorded with a reason: %+v", h)
	}
	if d := time.Until(h.Until); d < 9*time.Minute || d > reducingHold {
		t.Fatalf("hold length must be reducingHold (10m), until in %s", d)
	}

	// 롤백 직후 다시 늘리려는 요청 → 보류 + 사유 로그
	if ac.applyScale(job, 1, 3, 3) {
		t.Fatal("re-expansion right after a scale-up rollback must be held")
	}
	if !strings.Contains(buf.String(), "scale 1 -> 3 held: rollback hold") {
		t.Fatalf("held scale must be logged with the reason:\n%s", buf.String())
	}
	k.AssertNumberOfCalls(t, "ScaleWorkload", 2)

	// 같은 보류는 줄이는 방향을 막지 않는다(줄이는 방향은 reduceAllowed 의 10분 규칙이 맡는다).
	if ok, why := rollbackHoldAllows(job, time.Now(), 3, 2); !ok {
		t.Fatalf("scale-up hold must not block scale-down: %q", why)
	}

	// 보류 만료 뒤 → 허용
	ac.autoscalersMux.Lock()
	past := time.Now().Add(-time.Second)
	job.Details.RollbackHold.Until = past
	ac.autoscalersMux.Unlock()
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil).Once()
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("after the hold expires the scale-up must be allowed")
	}
	waitEffectState(t, ac, job.ID, types.EffectStateJudged)
}

// scale-down 롤백(다시 늘림) 뒤에는 줄이는 방향이 보류된다(reduceAllowed 의 LastScaleTime 규칙과 같은 10분).
func TestRollbackHoldAllowsDirection(t *testing.T) {
	now := time.Unix(100000, 0)
	job := &AutoscalingJob{Details: &types.AutoscalingDetails{}}
	if ok, _ := rollbackHoldAllows(job, now, 2, 4); !ok {
		t.Fatal("no hold: allowed")
	}
	job.Details.RollbackHold = &types.ScalingRollbackHold{Direction: ScalingHoldScaleDown, Until: now.Add(time.Minute), Reason: "r"}
	if ok, why := rollbackHoldAllows(job, now, 4, 2); ok || !strings.Contains(why, "scale_down") {
		t.Fatalf("scale-down within the hold: held (%q)", why)
	}
	if ok, _ := rollbackHoldAllows(job, now, 2, 4); !ok {
		t.Fatal("scale-down hold must not block scale-up")
	}
	if ok, _ := rollbackHoldAllows(job, now.Add(time.Minute), 4, 2); !ok {
		t.Fatal("hold ends at Until")
	}
}

// 스위치 꺼짐: 롤백이 없으니 보류도 없고, 다음 스케일은 지금처럼 진행된다.
func TestScalingRollbackSwitchOffNoHold(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil)
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(degradedScalingJudge{effect: types.EffectDegraded})
	ac.SetRollbackEnabled(false)
	job := newScalingJob(t, ac)
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("scale must be applied")
	}
	resp := waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	if resp.Details.RollbackHold != nil {
		t.Fatalf("switch off: no hold recorded, got %+v", resp.Details.RollbackHold)
	}
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("switch off: next scale unchanged (not held)")
	}
	waitEffectState(t, ac, job.ID, types.EffectStateJudged)
}
