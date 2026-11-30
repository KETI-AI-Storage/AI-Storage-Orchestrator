package controller

import (
	"context"
	"strings"
	"sync"
	"testing"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"
)

// main 이 넘기는 *k8s.Client 가 PDB 를 답한다.
var _ DisruptionBudgetReader = (*k8s.Client)(nil)

// graceK8s 는 퇴거 grace 와 PDB 를 기록·답하는 가짜 k8s 클라이언트다(DisruptionBudgetReader).
type graceK8s struct {
	MockK8sClient
	mu     sync.Mutex
	graces map[string]int64
	pdbs   map[string]struct {
		name    string
		allowed int32
	}
}

func (g *graceK8s) EvictPod(ctx context.Context, ns, name string, grace int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.graces == nil {
		g.graces = map[string]int64{}
	}
	g.graces[ns+"/"+name] = grace
	return nil
}

func (g *graceK8s) DisruptionBudgetFor(ctx context.Context, ns, pod string) (string, int32, bool, error) {
	p, ok := g.pdbs[ns+"/"+pod]
	return p.name, p.allowed, ok, nil
}

func victims() []types.PreemptionCandidate {
	return []types.PreemptionCandidate{
		{PodName: "train-0", PodNamespace: "ml", OwnerKind: "Job", OwnerName: "train", ResourceRequests: types.ResourceAmount{CPU: "500m"}},
		{PodName: "bare", PodNamespace: "ml", ResourceRequests: types.ResourceAmount{CPU: "500m"}},
		{PodName: "web-1", PodNamespace: "ml", OwnerKind: "ReplicaSet", OwnerName: "web-5d9", ResourceRequests: types.ResourceAmount{CPU: "500m"}},
		{PodName: "web-2", PodNamespace: "ml", OwnerKind: "ReplicaSet", OwnerName: "web-5d9", ResourceRequests: types.ResourceAmount{CPU: "500m"}},
	}
}

func TestPreemptionCheckpointGraceDefaultsOff(t *testing.T) {
	g := LoadPreemptionCheckpointGrace(func(string) string { return "" })
	if g.Enabled || g.Seconds != 30 {
		t.Fatalf("default %+v, want off with 30s", g)
	}
	env := map[string]string{"PREEMPTION_CHECKPOINT_GRACE_ENABLED": "true", "PREEMPTION_CHECKPOINT_GRACE_SECONDS": "120"}
	g = LoadPreemptionCheckpointGrace(func(k string) string { return env[k] })
	if !g.Enabled || g.Seconds != 120 {
		t.Fatalf("env %+v", g)
	}
	env["PREEMPTION_CHECKPOINT_GRACE_SECONDS"] = "-5"
	if g = LoadPreemptionCheckpointGrace(func(k string) string { return env[k] }); g.Seconds != 30 {
		t.Fatalf("invalid seconds must fall back to the documented default 30: %+v", g)
	}
}

func TestPreemptionWithoutCheckpointGraceKeepsTheRequestGrace(t *testing.T) {
	k := &graceK8s{}
	pc := NewPreemptionController(k)
	job := newPreemptJob("cpu", "1")
	job.Request.GracePeriodSeconds = 5
	if err := pc.executePreemption(job, victims()[:2]); err != nil {
		t.Fatal(err)
	}
	if k.graces["ml/train-0"] != 5 || job.Details.CheckpointGraceSeconds != nil {
		t.Fatalf("graces %v checkpoint %v", k.graces, job.Details.CheckpointGraceSeconds)
	}
	// 재개 가능 여부는 스위치와 무관하게 기록한다(동작 없음).
	if job.Details.PreemptedPods[0].Resume != "controller(Job/train)" || job.Details.PreemptedPods[1].Resume != "not_possible(bare pod)" {
		t.Fatalf("resume %+v", job.Details.PreemptedPods)
	}
}

func TestPreemptionCheckpointGraceGivesVictimsTimeAndRecordsResume(t *testing.T) {
	k := &graceK8s{}
	pc := NewPreemptionController(k)
	pc.SetCheckpointGrace(PreemptionCheckpointGrace{Enabled: true, Seconds: 90})
	job := newPreemptJob("cpu", "1")
	job.Request.GracePeriodSeconds = 5
	if err := pc.executePreemption(job, victims()[:2]); err != nil {
		t.Fatal(err)
	}
	if k.graces["ml/train-0"] != 90 || k.graces["ml/bare"] != 90 {
		t.Fatalf("victims must get the checkpoint grace: %v", k.graces)
	}
	d := job.Details
	if d.CheckpointGraceSeconds == nil || *d.CheckpointGraceSeconds != 90 || !strings.Contains(d.CheckpointGraceNote, "SIGTERM") {
		t.Fatalf("details grace %v note %q", d.CheckpointGraceSeconds, d.CheckpointGraceNote)
	}
	if d.PreemptedPods[0].Resume != "controller(Job/train)" || d.PreemptedPods[1].Resume != "not_possible(bare pod)" {
		t.Fatalf("resume %+v", d.PreemptedPods)
	}
	line := pc.p6Extra(job, nil)
	if !strings.Contains(line, "checkpoint_grace_s=90") || !strings.Contains(line, "resume=ml/train-0:controller(Job/train),ml/bare:not_possible(bare pod)") {
		t.Fatalf("P6 extra %q", line)
	}
}

func TestPreemptionCheckpointGraceSkipsServiceVictimsBeyondThePDB(t *testing.T) {
	k := &graceK8s{pdbs: map[string]struct {
		name    string
		allowed int32
	}{"ml/web-1": {"web-pdb", 1}, "ml/web-2": {"web-pdb", 1}}}
	pc := NewPreemptionController(k)
	pc.SetCheckpointGrace(PreemptionCheckpointGrace{Enabled: true, Seconds: 30})
	job := newPreemptJob("cpu", "1")
	if err := pc.executePreemption(job, victims()[2:]); err != nil {
		t.Fatal(err)
	}
	// PDB 가 1회 중단만 허용: 첫 번째만 퇴거, 두 번째는 사유와 함께 건너뛴다.
	if _, ok := k.graces["ml/web-2"]; ok || len(k.graces) != 1 {
		t.Fatalf("evicted %v, want only web-1", k.graces)
	}
	p := job.Details.PreemptedPods
	if p[0].Status != "success" || p[1].Status != "skipped" || !strings.Contains(p[1].ErrorMessage, "web-pdb") {
		t.Fatalf("pods %+v", p)
	}
}

func TestPreemptionWithoutPDBDoesNotInventAMinimum(t *testing.T) {
	k := &graceK8s{}
	pc := NewPreemptionController(k)
	pc.SetCheckpointGrace(PreemptionCheckpointGrace{Enabled: true, Seconds: 30})
	job := newPreemptJob("cpu", "1")
	if err := pc.executePreemption(job, victims()[2:]); err != nil {
		t.Fatal(err)
	}
	if len(k.graces) != 2 {
		t.Fatalf("no PDB selects them: both evicted, got %v", k.graces)
	}
}
