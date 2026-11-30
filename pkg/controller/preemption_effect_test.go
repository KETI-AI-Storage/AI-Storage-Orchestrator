package controller

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// preemptK8s 는 노드 파드·파드 정보·퇴거를 기록하는 가짜 k8s 클라이언트다.
type preemptK8s struct {
	MockK8sClient
	mu      sync.Mutex
	onNode  []types.PodRef
	info    map[string]*types.PodResourceInfo
	evicted []string
}

func (p *preemptK8s) ListPodsOnNode(ctx context.Context, nodeName string) ([]types.PodRef, error) {
	return p.onNode, nil
}

func (p *preemptK8s) GetPodResourceInfo(ctx context.Context, namespace, name string) (*types.PodResourceInfo, error) {
	if i, ok := p.info[namespace+"/"+name]; ok {
		c := *i
		return &c, nil
	}
	return nil, context.DeadlineExceeded
}

func (p *preemptK8s) EvictPod(ctx context.Context, namespace, name string, grace int64) error {
	p.mu.Lock()
	p.evicted = append(p.evicted, namespace+"/"+name)
	p.mu.Unlock()
	return nil
}

func (p *preemptK8s) evictedList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.evicted...)
}

func newPreemptK8s() *preemptK8s {
	k := &preemptK8s{info: map[string]*types.PodResourceInfo{}}
	add := func(name string, prio int32, cpuM int64, node bool) {
		k.info["ml/"+name] = &types.PodResourceInfo{PodName: name, PodNamespace: "ml", PriorityValue: prio, CPURequest: cpuM,
			MemoryRequest: 64 << 20, UID: "uid-" + name, CreationTime: time.Now().Add(-time.Hour)}
		if node {
			k.onNode = append(k.onNode, types.PodRef{Namespace: "ml", Name: name})
		}
	}
	add("hi", 1000, 2000, false) // beneficiary (Pending)
	add("low-a", 0, 1000, true)
	add("low-b", 0, 1500, true)
	add("same", 1000, 4000, true) // same priority as the beneficiary: never a victim
	add("higher", 5000, 4000, true)
	return k
}

type fakePreemptionJudge struct {
	before types.OperatorEffectSample
	eff    types.OperatorEffectV1
	freed  types.MeasuredFreedRequests
	mu     sync.Mutex
	in     *PreemptionEffectInput
}

func (f *fakePreemptionJudge) CaptureBeneficiary(ctx context.Context, ns, name string) (types.OperatorEffectSample, string) {
	return f.before, "tr-hi"
}

func (f *fakePreemptionJudge) JudgePreemption(ctx context.Context, in PreemptionEffectInput) (types.OperatorEffectV1, types.MeasuredFreedRequests) {
	f.mu.Lock()
	f.in = &in
	f.mu.Unlock()
	return f.eff, f.freed
}

func zeroSample() types.OperatorEffectSample {
	v := 0.0
	return types.OperatorEffectSample{Value: &v}
}

func waitPreemption(t *testing.T, pc *PreemptionController, id string, cond func(*types.PreemptionResponse) bool) *types.PreemptionResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := pc.GetPreemption(id)
		if err == nil && cond(r) {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := pc.GetPreemption(id)
	t.Fatalf("condition not reached: %+v", r.Details)
	return nil
}

func TestPreemptionWithBeneficiaryEvictsOnlyLowerPriorityPods(t *testing.T) {
	k := newPreemptK8s()
	pc := NewPreemptionController(k)
	one := 1.0
	j := &fakePreemptionJudge{before: zeroSample(),
		eff:   types.OperatorEffectV1{Operator: "preemption", Effect: types.EffectImproved, Basis: "beneficiary_scheduled", Verification: types.VerificationVerified, After: &types.OperatorEffectSample{Value: &one}},
		freed: types.MeasuredFreedRequests{Availability: "available", CPUMilli: 2500, CPU: "2500m", Gone: []string{"ml/low-a", "ml/low-b"}}}
	pc.SetPreemptionEffectJudge(j)
	// min_priority above the beneficiary's priority must be capped at the beneficiary's priority
	resp, err := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "2000m",
		MinPriority: 9000, BeneficiaryPod: "hi", BeneficiaryNamespace: "ml"})
	if err != nil {
		t.Fatal(err)
	}
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	ev := strings.Join(k.evictedList(), ",")
	if ev != "ml/low-b,ml/low-a" {
		t.Fatalf("evicted %q (want only lower-priority pods, larger request first)", ev)
	}
	d := r.Details
	if d.Beneficiary != "ml/hi" || d.BeneficiaryPriority == nil || *d.BeneficiaryPriority != 1000 {
		t.Fatalf("beneficiary %q %v", d.Beneficiary, d.BeneficiaryPriority)
	}
	for _, c := range d.PreemptionCandidates {
		if c.PriorityValue >= 1000 {
			t.Fatalf("candidate with priority >= beneficiary: %+v", c)
		}
	}
	if d.Effect == nil || d.Effect.Effect != types.EffectImproved || d.Effect.TraceID != "tr-hi" {
		t.Fatalf("effect %+v", d.Effect)
	}
	if d.MeasuredFreed.Availability != "available" || !d.TargetAchieved || d.TargetBasis != "measured_freed_requests" {
		t.Fatalf("freed %+v achieved %v basis %q", d.MeasuredFreed, d.TargetAchieved, d.TargetBasis)
	}
	if j.in == nil || len(j.in.Evicted) != 2 || j.in.Evicted[0].UID == "" || j.in.BeneficiaryName != "hi" || j.in.NodeName != "w1" {
		t.Fatalf("judge input %+v", j.in)
	}
}

func TestPreemptionTargetAchievedUsesMeasuredFreedNotRequests(t *testing.T) {
	k := newPreemptK8s()
	pc := NewPreemptionController(k)
	// requests released = 2500m >= 2000m, but only 1000m measured freed (low-b still allocated)
	pc.SetPreemptionEffectJudge(&fakePreemptionJudge{before: zeroSample(),
		eff:   types.OperatorEffectV1{Operator: "preemption", Effect: types.EffectNoEffect},
		freed: types.MeasuredFreedRequests{Availability: "available", CPUMilli: 1000, StillAllocated: []string{"ml/low-b"}}})
	resp, _ := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "2000m",
		BeneficiaryPod: "hi", BeneficiaryNamespace: "ml"})
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	if r.Details.TargetAchieved {
		t.Fatalf("target achieved from requests: %+v", r.Details)
	}
}

func TestPreemptionNoLowerPriorityCandidateRecordsNoEviction(t *testing.T) {
	k := newPreemptK8s()
	k.info["ml/hi"].PriorityValue = -10 // nothing on the node is lower
	pc := NewPreemptionController(k)
	pc.SetPreemptionEffectJudge(&fakePreemptionJudge{before: zeroSample()})
	resp, _ := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "2000m",
		BeneficiaryPod: "hi", BeneficiaryNamespace: "ml"})
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Status == types.PreemptionStatusCompleted })
	if len(k.evictedList()) != 0 || r.Details.EffectState != types.EffectStateNoneRecorded {
		t.Fatalf("evicted %v effect_state %q", k.evictedList(), r.Details.EffectState)
	}
}

func TestPreemptionBeneficiaryAlreadyScheduledEvictsNothing(t *testing.T) {
	k := newPreemptK8s()
	pc := NewPreemptionController(k)
	one := 1.0
	pc.SetPreemptionEffectJudge(&fakePreemptionJudge{before: types.OperatorEffectSample{Value: &one}})
	resp, _ := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "2000m",
		BeneficiaryPod: "hi", BeneficiaryNamespace: "ml"})
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Status == types.PreemptionStatusCompleted })
	if len(k.evictedList()) != 0 || r.Details.EffectState != types.EffectStateNoneRecorded {
		t.Fatalf("evicted %v state %q", k.evictedList(), r.Details.EffectState)
	}
}

func TestPreemptionMissingBeneficiaryFails(t *testing.T) {
	k := newPreemptK8s()
	pc := NewPreemptionController(k)
	resp, _ := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "1",
		BeneficiaryPod: "ghost", BeneficiaryNamespace: "ml"})
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Status == types.PreemptionStatusFailed })
	if len(k.evictedList()) != 0 || !strings.Contains(r.Details.ErrorMessage, "beneficiary") {
		t.Fatalf("evicted %v err %q", k.evictedList(), r.Details.ErrorMessage)
	}
}

func TestPreemptionWithoutJudgeIsUnknownWithReason(t *testing.T) {
	k := newPreemptK8s()
	pc := NewPreemptionController(k)
	resp, _ := pc.StartPreemption(&types.PreemptionRequest{NodeName: "w1", Namespace: "ml", ResourceType: "cpu", TargetAmount: "2000m",
		BeneficiaryPod: "hi", BeneficiaryNamespace: "ml"})
	r := waitPreemption(t, pc, resp.PreemptionID, func(r *types.PreemptionResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	if r.Details.Effect.Effect != types.EffectUnknown || r.Details.MeasuredFreed.Availability != "unavailable" || r.Details.MeasuredFreed.Reason == "" {
		t.Fatalf("details %+v", r.Details)
	}
	if r.Details.TargetAchieved || !strings.HasPrefix(r.Details.TargetBasis, "unavailable") {
		t.Fatalf("target %v %q", r.Details.TargetAchieved, r.Details.TargetBasis)
	}
}

func TestPreemptionSelectionTieBreakLargerRequestThenName(t *testing.T) {
	pc := NewPreemptionController(new(MockK8sClient))
	job := &PreemptionJob{Request: &types.PreemptionRequest{ResourceType: "cpu", TargetAmount: "1500m", MaxPodsToPreempt: 10, Strategy: "lowest_priority"}}
	c := []types.PreemptionCandidate{
		{PodName: "b", PodNamespace: "ml", PriorityValue: 0, ResourceRequests: types.ResourceAmount{CPU: "500m"}},
		{PodName: "a", PodNamespace: "ml", PriorityValue: 0, ResourceRequests: types.ResourceAmount{CPU: "500m"}},
		{PodName: "z", PodNamespace: "ml", PriorityValue: 0, ResourceRequests: types.ResourceAmount{CPU: "2"}},
		{PodName: "y", PodNamespace: "ml", PriorityValue: -5, PreemptionScore: -5, ResourceRequests: types.ResourceAmount{CPU: "100m"}},
	}
	sortPreemptionCandidates(job.Request, c)
	var names []string
	for _, x := range c {
		names = append(names, x.PodName)
	}
	if strings.Join(names, ",") != "y,z,a,b" {
		t.Fatalf("order %v", names)
	}
	sel := pc.selectPodsToPreempt(job, c)
	if len(sel) != 2 || sel[1].PodName != "z" {
		t.Fatalf("selected %+v", sel)
	}
}
