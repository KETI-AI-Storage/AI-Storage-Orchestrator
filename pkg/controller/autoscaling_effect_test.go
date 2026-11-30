package controller

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/mock"
)

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string               { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func captureLog(t *testing.T) *safeBuf {
	buf := &safeBuf{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

type fakeScalingJudge struct {
	mu        sync.Mutex
	captured  int
	release   chan struct{}
	gotBefore int32
	gotAfter  int32
}

func (f *fakeScalingJudge) CaptureScalingBefore(ctx context.Context, ns, name, kind string, replicas int32) (types.OperatorEffectSample, string) {
	f.mu.Lock()
	f.captured++
	f.mu.Unlock()
	v := 90.0
	return types.OperatorEffectSample{Value: &v}, "tr-1"
}

func (f *fakeScalingJudge) JudgeScaling(ctx context.Context, ns, name, kind string, before types.OperatorEffectSample, rb, ra int32, scaledAt time.Time) types.OperatorEffectV1 {
	if f.release != nil {
		<-f.release
	}
	f.mu.Lock()
	f.gotBefore, f.gotAfter = rb, ra
	f.mu.Unlock()
	a := 45.0
	now := time.Now()
	return types.OperatorEffectV1{Operator: "scaling", Effect: types.EffectImproved, Basis: "per_pod_cpu_util_vs_request_pct",
		Before: &before, After: &types.OperatorEffectSample{Value: &a}, Verification: types.VerificationVerified, Reason: "relief", JudgedAt: &now}
}

func newScalingJob(t *testing.T, ac *AutoscalingController) *AutoscalingJob {
	resp, err := ac.CreateAutoscaler(&types.AutoscalingRequest{WorkloadName: "w", WorkloadNamespace: "ns", WorkloadType: "deployment",
		MinReplicas: 1, MaxReplicas: 5, TargetCPU: 80})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ac.DeleteAutoscaler(resp.AutoscalingID) })
	ac.autoscalersMux.RLock()
	defer ac.autoscalersMux.RUnlock()
	return ac.autoscalers[resp.AutoscalingID]
}

func waitEffectState(t *testing.T, ac *AutoscalingController, id, state string) *types.AutoscalingResponse {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := ac.GetAutoscaler(id)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Details.EffectState == state {
			return resp
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("effect state never reached %s", state)
	return nil
}

func TestAutoscalerWithoutScaleEventRecordsNoEffect(t *testing.T) {
	ac := NewAutoscalingController(new(MockK8sClient))
	job := newScalingJob(t, ac)
	resp, _ := ac.GetAutoscaler(job.ID)
	if resp.Details.EffectState != types.EffectStateNoneRecorded || resp.Details.Effect != nil {
		t.Fatalf("no scale event must not be judged: %+v", resp.Details)
	}
}

func TestScaleEventIsJudgedExposedAndLogged(t *testing.T) {
	buf := captureLog(t)
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil)
	judge := &fakeScalingJudge{}
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(judge)
	job := newScalingJob(t, ac)
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("scale must be applied")
	}
	resp := waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	e := resp.Details.Effect
	if e == nil || e.Effect != types.EffectImproved || e.Verification != types.VerificationVerified || e.JudgedAt == nil || e.TraceID != "tr-1" {
		t.Fatalf("effect %+v", e)
	}
	if judge.gotBefore != 1 || judge.gotAfter != 3 {
		t.Fatalf("replicas passed %d->%d", judge.gotBefore, judge.gotAfter)
	}
	line := buf.String()
	if !strings.Contains(line, `trace_id=tr-1 [P6] scaling result status=succeeded effect=IMPROVED basis=per_pod_cpu_util_vs_request_pct before=90.0 after=45.0 verification=verified`) ||
		!strings.Contains(line, "replicas_before=1 replicas_after=3") {
		t.Fatalf("P6 line missing/wrong:\n%s", line)
	}
}

func TestScaleHeldWhileEffectWindowPending(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil).Once()
	judge := &fakeScalingJudge{release: make(chan struct{})}
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(judge)
	job := newScalingJob(t, ac)
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("first scale must be applied")
	}
	waitEffectState(t, ac, job.ID, types.EffectStatePending)
	if ac.applyScale(job, 3, 5, 5) {
		t.Fatal("a second scale during the after-window would contaminate the judgement; it must be held")
	}
	close(judge.release)
	waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	k.AssertNumberOfCalls(t, "ScaleWorkload", 1)
}

func TestScaleWithoutJudgeIsUnknownWithReason(t *testing.T) {
	buf := captureLog(t)
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(2)).Return(nil)
	ac := NewAutoscalingController(k)
	job := newScalingJob(t, ac)
	ac.applyScale(job, 1, 2, 2)
	resp := waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	if resp.Details.Effect.Effect != types.EffectUnknown || !strings.Contains(resp.Details.Effect.Reason, "not configured") {
		t.Fatalf("got %+v", resp.Details.Effect)
	}
	if !strings.Contains(buf.String(), "trace_id=- [P6] scaling result status=succeeded effect=UNKNOWN") {
		t.Fatalf("log: %s", buf.String())
	}
}

func TestFailedScaleIsNotJudged(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(2)).Return(assertErr("boom"))
	judge := &fakeScalingJudge{}
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(judge)
	job := newScalingJob(t, ac)
	if ac.applyScale(job, 1, 2, 2) {
		t.Fatal("failed scale reported as applied")
	}
	resp, _ := ac.GetAutoscaler(job.ID)
	if resp.Details.EffectState != types.EffectStateNoneRecorded {
		t.Fatalf("state %s", resp.Details.EffectState)
	}
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
