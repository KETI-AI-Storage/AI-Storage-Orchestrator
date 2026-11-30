package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// provK8s 는 PVC 생성·binder 파드·Bound 대기를 기록하는 가짜 k8s 클라이언트다.
type provK8s struct {
	MockK8sClient
	mu       sync.Mutex
	pvcs     []string
	sizes    []string
	modes    []string
	bindErr  error
	deleted  []string
	waitedOn []string
}

func (p *provK8s) CreatePVCWithAnnotations(ctx context.Context, ns, name, size, sc, mode string, labels, ann map[string]string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pvcs, p.sizes, p.modes = append(p.pvcs, ns+"/"+name), append(p.sizes, size), append(p.modes, mode)
	return nil
}

func (p *provK8s) CreateBindingPodForPVC(ctx context.Context, ns, pvc, pod string) error { return nil }

func (p *provK8s) DeletePod(ctx context.Context, ns, name string) error {
	p.mu.Lock()
	p.deleted = append(p.deleted, ns+"/"+name)
	p.mu.Unlock()
	return nil
}

func (p *provK8s) WaitForPVCReady(ctx context.Context, ns, name string, timeout int) error {
	p.mu.Lock()
	p.waitedOn = append(p.waitedOn, ns+"/"+name)
	p.mu.Unlock()
	return p.bindErr
}

func (p *provK8s) created() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.pvcs...)
}

type fakeProvisioningJudge struct {
	before types.OperatorEffectSample
	eff    types.OperatorEffectV1
	mu     sync.Mutex
	in     *ProvisioningEffectInput
	caught []string
}

func (f *fakeProvisioningJudge) CaptureBlocked(ctx context.Context, ns, pod, claim string) (types.OperatorEffectSample, string) {
	f.mu.Lock()
	f.caught = append(f.caught, ns+"/"+pod+"@"+claim)
	f.mu.Unlock()
	return f.before, "tr-w"
}

func (f *fakeProvisioningJudge) JudgeProvisioning(ctx context.Context, in ProvisioningEffectInput) types.OperatorEffectV1 {
	f.mu.Lock()
	f.in = &in
	f.mu.Unlock()
	return f.eff
}

func waitProvisioning(t *testing.T, pc *ProvisioningController, id string, cond func(*types.ProvisioningResponse) bool) *types.ProvisioningResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := pc.GetProvisioning(id)
		if err == nil && cond(r) {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := pc.GetProvisioning(id)
	t.Fatalf("condition not reached: status=%s details=%+v", r.Status, r.Details)
	return nil
}

func blockedReq() *types.ProvisioningRequest {
	return &types.ProvisioningRequest{WorkloadName: "w", WorkloadNamespace: "ml", WorkloadType: "training", StorageSize: "2Gi",
		StorageClass: "NVME", AccessMode: "ReadWriteOnce", PVCName: "w-input", BlockedPod: "w"}
}

func TestProvisioningCreatesTheDeclaredClaimAndJudgesTheBlockedPod(t *testing.T) {
	buf := captureLog(t)
	k := &provK8s{}
	pc := NewProvisioningController(k, nil, nil, nil)
	one := 1.0
	j := &fakeProvisioningJudge{before: zeroSample(), eff: types.OperatorEffectV1{Operator: "provisioning", Effect: types.EffectImproved,
		Basis: "blocked_workload_unblocked", Verification: types.VerificationVerified, Before: &types.OperatorEffectSample{Value: new(float64)},
		After: &types.OperatorEffectSample{Value: &one}, Reason: "claim w-input Bound; pod scheduled"}}
	pc.SetProvisioningEffectJudge(j)
	resp, err := pc.CreateProvisioning(blockedReq())
	if err != nil {
		t.Fatal(err)
	}
	r := waitProvisioning(t, pc, resp.ProvisioningID, func(r *types.ProvisioningResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	if got := strings.Join(k.created(), ","); got != "ml/w-input" {
		t.Fatalf("created %q, want exactly the claim the pod references", got)
	}
	if k.sizes[0] != "2Gi" || k.modes[0] != "ReadWriteOnce" {
		t.Fatalf("size/mode %v %v", k.sizes, k.modes)
	}
	if r.Status != types.ProvisioningStatusReady || r.Details.PVCName != "w-input" || r.Details.BlockedPod != "ml/w" ||
		r.Details.Effect == nil || r.Details.Effect.Effect != types.EffectImproved {
		t.Fatalf("status %s details %+v", r.Status, r.Details)
	}
	j.mu.Lock()
	in, caught := j.in, strings.Join(j.caught, ",")
	j.mu.Unlock()
	if caught != "ml/w@w-input" || in == nil || in.PodName != "w" || in.ClaimName != "w-input" || in.ActedAt.IsZero() {
		t.Fatalf("judge input %+v caught %q", in, caught)
	}
	line := buf.String()
	if !strings.Contains(line, "trace_id=tr-w [P6] provisioning result status=bound effect=IMPROVED basis=blocked_workload_unblocked before=0.0 after=1.0") ||
		!strings.Contains(line, "claim=ml/w-input") || !strings.Contains(line, "blocked_pod=ml/w") || !strings.Contains(line, "size=2Gi") ||
		!strings.Contains(line, "provisioning="+resp.ProvisioningID) {
		t.Fatalf("P6 line missing or incomplete:\n%s", line)
	}
}

func TestProvisioningWithoutBlockedPodRecordsNoEffect(t *testing.T) {
	buf := captureLog(t)
	k := &provK8s{}
	pc := NewProvisioningController(k, nil, nil, nil)
	pc.SetProvisioningEffectJudge(&fakeProvisioningJudge{})
	req := blockedReq()
	req.BlockedPod, req.PVCName = "", ""
	resp, err := pc.CreateProvisioning(req)
	if err != nil {
		t.Fatal(err)
	}
	r := waitProvisioning(t, pc, resp.ProvisioningID, func(r *types.ProvisioningResponse) bool { return r.Status == types.ProvisioningStatusReady })
	if r.Details.EffectState != types.EffectStateNoneRecorded || r.Details.Effect != nil {
		t.Fatalf("details %+v", r.Details)
	}
	if !strings.Contains(buf.String(), "[P6] provisioning result status=bound effect=UNKNOWN") || !strings.Contains(buf.String(), "no blocked workload pod") {
		t.Fatalf("P6 line:\n%s", buf.String())
	}
}

func TestProvisioningBindFailureLogsUnknownAndFails(t *testing.T) {
	buf := captureLog(t)
	k := &provK8s{bindErr: errors.New("timeout waiting for Bound")}
	pc := NewProvisioningController(k, nil, nil, nil)
	j := &fakeProvisioningJudge{before: zeroSample()}
	pc.SetProvisioningEffectJudge(j)
	resp, err := pc.CreateProvisioning(blockedReq())
	if err != nil {
		t.Fatal(err)
	}
	r := waitProvisioning(t, pc, resp.ProvisioningID, func(r *types.ProvisioningResponse) bool { return r.Status == types.ProvisioningStatusFailed })
	if r.Details.EffectState != types.EffectStateNoneRecorded || !strings.Contains(r.Details.FailureReason, "timeout waiting for Bound") {
		t.Fatalf("details %+v", r.Details)
	}
	j.mu.Lock()
	judged := j.in != nil
	j.mu.Unlock()
	if judged {
		t.Fatal("no effect judgement without a Bound claim")
	}
	if !strings.Contains(buf.String(), "[P6] provisioning result status=failed effect=UNKNOWN") {
		t.Fatalf("P6 line:\n%s", buf.String())
	}
}

func TestProvisioningRequiresADeclaredSizeAndValidClaim(t *testing.T) {
	pc := NewProvisioningController(&provK8s{}, nil, nil, nil)
	auto := &types.ProvisioningRequest{WorkloadName: "w", WorkloadNamespace: "ml", WorkloadType: "training", AutoSize: true}
	if _, err := pc.CreateProvisioning(auto); err == nil || !strings.Contains(err.Error(), "storage_size") {
		t.Fatalf("auto_size without a declared size must fail with a reason, got %v", err)
	}
	r := blockedReq()
	r.PVCName = ""
	if _, err := pc.CreateProvisioning(r); err == nil || !strings.Contains(err.Error(), "pvc_name") {
		t.Fatalf("blocked_pod without pvc_name must fail, got %v", err)
	}
	r = blockedReq()
	r.PVCName = "Bad_Name"
	if _, err := pc.CreateProvisioning(r); err == nil || !strings.Contains(err.Error(), "pvc_name") {
		t.Fatalf("invalid pvc_name must fail, got %v", err)
	}
}

func TestProvisioningReportsNoInventedPerformanceOrSize(t *testing.T) {
	pc := NewProvisioningController(&provK8s{bindErr: errors.New("stop")}, nil, nil, nil)
	resp, err := pc.CreateProvisioning(blockedReq())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(resp)
	if strings.Contains(string(b), "estimated_") || strings.Contains(string(b), "_mbps") || strings.Contains(string(b), "iops") {
		t.Fatalf("response carries profile performance figures as if measured: %s", b)
	}
	for _, wt := range []string{"training", "inference", "data-pipeline", "mystery"} {
		rec := pc.GetRecommendation(wt)
		if rec.RecommendedSize != "" {
			t.Fatalf("%s: recommended size %q has no measured basis", wt, rec.RecommendedSize)
		}
		rb, _ := json.Marshal(rec)
		if strings.Contains(string(rb), "_mbps") || strings.Contains(string(rb), "\"iops\"") {
			t.Fatalf("%s: recommendation carries profile figures: %s", wt, rb)
		}
	}
}
