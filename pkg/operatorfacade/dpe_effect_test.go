package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

type fakeProgress map[string]types.ProgressReading

func (f fakeProgress) LatestProgress(ns, pod string) (types.ProgressReading, bool) {
	r, ok := f[ns+"/"+pod]
	return r, ok
}

func measured(rate float64, fileTime time.Time, window float64) types.ProgressReading {
	return types.ProgressReading{Status: "measured", RateSamplesPerSec: rate, WindowSeconds: window, FileTime: fileTime, ObservedAt: fileTime}
}

// 이동 전: 원본 파드의 처리율과 DPE(처리율 / 측정 CPU 코어)를 기록한다.
func TestCaptureBeforeRecordsProgressRateAndDPE(t *testing.T) {
	s := MigrationClosedLoop{Usage: &fakeUsage{nodeBefore: 95, podBefore: 2000}, Now: time.Now,
		Progress: fakeProgress{"ml/pod-1": measured(40, time.Now(), 10)}}
	p := cpuPlan()
	s.captureBeforeUsage(context.Background(), p)
	if r, _ := floatParameter(p.Parameters, paramBeforeProgressRate); r != 40 {
		t.Fatalf("before rate=%v", p.Parameters[paramBeforeProgressRate])
	}
	if d, _ := floatParameter(p.Parameters, paramBeforeDPE); d != 20 { // 40 samples/s / 2 cores
		t.Fatalf("before dpe=%v", p.Parameters[paramBeforeDPE])
	}
}

func TestCaptureBeforeStatesWhyProgressIsUnavailable(t *testing.T) {
	s := MigrationClosedLoop{Usage: &fakeUsage{nodeBefore: 95, podBefore: 2000}, Now: time.Now,
		Progress: fakeProgress{"ml/pod-1": {Status: "unavailable", Reason: "progress file not updated for 300s"}}}
	p := cpuPlan()
	s.captureBeforeUsage(context.Background(), p)
	if !strings.Contains(stringParameter(p.Parameters, paramBeforeProgressReason), "not updated for 300s") {
		t.Fatalf("reason=%q", stringParameter(p.Parameters, paramBeforeProgressReason))
	}
	if _, ok := p.Parameters[paramBeforeProgressRate]; ok {
		t.Fatal("rate recorded although unavailable")
	}
}

// 이동 뒤: 처리율(samples/s)이 있으면 그것으로 진행을 판정한다(파드 CPU 는 대리 지표일 때만).
func TestJudgeUsesProgressRateWhenBothSidesMeasured(t *testing.T) {
	moved := time.Now().Add(-2 * time.Minute)
	s := guardLoopFor(t, &fakeUsage{nodeBefore: 95, nodeAfter: 30, podBefore: 2000, podAfter: 1500, afterAt: time.Now()})
	s.Progress = fakeProgress{"ml/pod-1-migrated": measured(60, time.Now(), 10)}
	p := cpuPlan()
	p.Parameters[paramReliefResource] = "cpu"
	p.Parameters[paramBeforeSourcePct], p.Parameters[paramBeforeWorkloadCPUM] = 95.0, 2000.0
	p.Parameters[paramBeforeProgressRate], p.Parameters[paramBeforeDPE] = 40.0, 20.0
	p.Parameters[migratedPodParam] = "pod-1-migrated"
	eff := s.judgeResourceRelief(context.Background(), p, moved)
	if eff.ProgressBasis != "progress_rate" || eff.Classification != "IMPROVED" || *eff.ProgressDeltaRatio != 0.5 {
		t.Fatalf("effect=%+v delta=%v", eff, eff.ProgressDeltaRatio)
	}
	if *eff.BeforeRate != 40 || *eff.AfterRate != 60 || *eff.AfterDPE != 40 { // 60 / 1.5 cores
		t.Fatalf("rates/dpe: %+v", eff)
	}
}

func TestJudgeFallsBackToCPUProxyAndSaysWhy(t *testing.T) {
	moved := time.Now().Add(-2 * time.Minute)
	s := guardLoopFor(t, &fakeUsage{nodeBefore: 95, nodeAfter: 30, podBefore: 2000, podAfter: 2400, afterAt: time.Now()})
	s.Progress = fakeProgress{}
	p := cpuPlan()
	p.Parameters[paramReliefResource] = "cpu"
	p.Parameters[paramBeforeSourcePct], p.Parameters[paramBeforeWorkloadCPUM] = 95.0, 2000.0
	p.Parameters[paramBeforeProgressReason] = "workload declares no progress file (KETI_PROGRESS_FILE)"
	p.Parameters[migratedPodParam] = "pod-1-migrated"
	eff := s.judgeResourceRelief(context.Background(), p, moved)
	if eff.ProgressBasis != "pod_cpu_proxy" || eff.Classification != "IMPROVED" || !strings.Contains(eff.ProgressUnavailableReason, "no progress file") {
		t.Fatalf("effect=%+v", eff)
	}
}

func guardLoopFor(t *testing.T, u *fakeUsage) MigrationClosedLoop {
	t.Helper()
	u.nodeCalls, u.podCalls = 1, 1 // judge reads the after values
	return MigrationClosedLoop{Usage: u, Now: time.Now, AfterSnapshotWait: time.Second, PollingInterval: time.Millisecond,
		EffectRules: EffectRules{Version: "test"}}
}
