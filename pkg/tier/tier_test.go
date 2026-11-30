package tier

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const ns = "kubeflow-user-example-com"

func mapping(t *testing.T) *Mapping {
	t.Helper()
	m, err := LoadMapping(filepath.Join("..", "..", "configs", "tier-mapping-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sc(name string, params map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "cluster.local/nfs-subdir-external-provisioner", Parameters: params}
}

func boundPair(pvc, pv, class, path string, pvLabels map[string]string) []runtime.Object {
	return []runtime.Object{
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: pvc, Namespace: ns, UID: k8stypes.UID("uid-" + pvc)}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pv, StorageClassName: &class}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pv, Labels: pvLabels}, Spec: corev1.PersistentVolumeSpec{StorageClassName: class,
			PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "10.0.4.80", Path: path}}}},
	}
}

func cluster() *fake.Clientset {
	objs := []runtime.Object{
		sc("storage-l1", map[string]string{"tier": "L1"}), sc("storage-l2", map[string]string{"tier": "L2"}),
		sc("storage-l3", map[string]string{"tier": "L3"}), sc("storage-s3", map[string]string{"tier": "S3"}),
		sc("storage-performance", map[string]string{"tier": "performance"}), sc("nfs-client", map[string]string{"archiveOnDelete": "true"}),
		sc("storage-nvme", map[string]string{"tier": "NVME"}), sc("storage-hdd", map[string]string{"tier": "HDD"}),
		sc("storage-odd", map[string]string{"tier": "quantum"}),
	}
	objs = append(objs, boundPair("t-l2", "pv-l2", "storage-l2", "/mnt/nfs-volume/l2", nil)...)
	objs = append(objs, boundPair("t-l3", "pv-l3", "storage-l3", "/mnt/nfs-volume/l3", nil)...)
	objs = append(objs, boundPair("t-l1", "pv-l1", "storage-l1", "/mnt/nfs-volume/l1", nil)...)
	objs = append(objs, boundPair("t-s3", "pv-s3", "storage-s3", "/mnt/nfs-volume/s3", nil)...)
	objs = append(objs, boundPair("t-perf", "pv-perf", "storage-performance", "/mnt/nfs-volume/perf", nil)...)
	objs = append(objs, boundPair("t-nvme", "pv-nvme", "storage-nvme", "/mnt/nfs-volume/nvme", nil)...)
	objs = append(objs, boundPair("t-hdd", "pv-hdd", "storage-hdd", "/mnt/nfs-volume/hdd", nil)...)
	objs = append(objs, boundPair("t-odd", "pv-odd", "storage-odd", "/mnt/nfs-volume/odd", nil)...)
	objs = append(objs, boundPair("t-plain", "pv-plain", "nfs-client", "/mnt/nfs-volume/plain", nil)...)
	objs = append(objs, boundPair("t-labeled", "pv-labeled", "storage-l2", "/mnt/nfs-volume/lab", map[string]string{LabelTier: "Tier2", LabelPool: "coldpool", LabelSource: "synthetic"})...)
	pending := "storage-l2"
	objs = append(objs, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "t-pending", Namespace: ns}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &pending}})
	return fake.NewSimpleClientset(objs...)
}

func TestLoadMappingRequiresFile(t *testing.T) {
	if _, err := LoadMapping("/nonexistent.yaml"); err == nil {
		t.Fatal("missing mapping file must be an explicit error (no silent default)")
	}
	m := mapping(t)
	if m.Logical["NVME"].Tier != Tier1 || m.Logical["NVME"].Pool != "nvmepool" || m.Logical["HDD"].Tier != Tier2 || m.Logical["HDD"].Pool != "coldpool" {
		t.Fatalf("mapping = %+v", m)
	}
}

// TestNormalizeTwoTierContract는 v2.10 2티어 계약의 레거시 정규화 목록(대소문자 무시)을 검증한다.
func TestNormalizeTwoTierContract(t *testing.T) {
	m := mapping(t)
	nvme := []string{"NVME", "L1", "L2", "storage-l1", "storage-l2", "burst", "cache", "performance", "storage-burst", "storage-cache", "storage-performance", "nvme", "storage-nvme", "ssd", "fast", "ultra-fast", "Storage-NVMe", " l2 "}
	hdd := []string{"HDD", "L3", "S3", "storage-l3", "storage-s3", "capacity", "archive", "storage-capacity", "storage-archive", "hdd", "storage-hdd", "cold", "s3"}
	for _, v := range nvme {
		if got := m.Normalize(v); got != "NVME" {
			t.Errorf("Normalize(%q) = %q, want NVME", v, got)
		}
	}
	for _, v := range hdd {
		if got := m.Normalize(v); got != "HDD" {
			t.Errorf("Normalize(%q) = %q, want HDD", v, got)
		}
	}
	// 모르는 값은 HDD로 떨어뜨리지 않고 판정 불가("")다.
	for _, v := range []string{"", "quantum", "Tier1", "L4", "checkpoint-immediate"} {
		if got := m.Normalize(v); got != "" {
			t.Errorf("Normalize(%q) = %q, want \"\" (판정 불가)", v, got)
		}
	}
	if _, _, _, err := m.ForWrite("quantum"); err == nil {
		t.Fatal("unknown write target must be an explicit error")
	}
	for target, want := range map[string]string{"S3": "coldpool", "L1": "nvmepool", "storage-hdd": "coldpool", "NVME": "nvmepool", "Tier2": "coldpool", "nvmepool": "nvmepool"} {
		pool, _, fold, err := m.ForWrite(target)
		if err != nil || pool != want || fold != "" {
			t.Errorf("ForWrite(%q) = %q fold=%q err=%v, want %q", target, pool, fold, err, want)
		}
	}
}

func TestSyntheticReadPVCToPVToSCToPoolToTier(t *testing.T) {
	r := &Synthetic{Client: cluster(), Mapping: mapping(t)}
	ctx := context.Background()
	cases := []struct {
		pvc, logical string
		tier         Tier
		pool         string
		reasonHas    string
	}{
		{"t-l2", "NVME", Tier1, "nvmepool", ""},
		{"t-l3", "HDD", Tier2, "coldpool", ""},
		{"t-perf", "NVME", Tier1, "nvmepool", ""},
		{"t-l1", "NVME", Tier1, "nvmepool", ""},
		{"t-s3", "HDD", Tier2, "coldpool", ""},
		{"t-nvme", "NVME", Tier1, "nvmepool", ""},
		{"t-hdd", "HDD", Tier2, "coldpool", ""},
		{"t-odd", "", Unknown, "", "quantum"},
		{"t-plain", "", Unknown, "", "티어"},
	}
	for _, c := range cases {
		got, err := r.ResolvePVC(ctx, ns, c.pvc)
		if err != nil {
			t.Fatalf("%s: %v", c.pvc, err)
		}
		if got.Tier != c.tier || got.Pool != c.pool || got.LogicalTier != c.logical || got.Source != SourceSynthetic {
			t.Fatalf("%s = %+v", c.pvc, got)
		}
		if c.reasonHas != "" && !strings.Contains(got.Reason, c.reasonHas) {
			t.Fatalf("%s reason = %q", c.pvc, got.Reason)
		}
		if got.PV == "" || got.Path == "" {
			t.Fatalf("%s must carry PV and path for lfs replacement: %+v", c.pvc, got)
		}
	}
	lab, _ := r.ResolvePVC(ctx, ns, "t-labeled")
	if lab.Tier != Tier2 || lab.Pool != "coldpool" || !strings.Contains(lab.Basis, "pv-label") {
		t.Fatalf("pv label must take precedence over SC: %+v", lab)
	}
	if p, err := r.ResolvePVC(ctx, ns, "t-pending"); err != nil || p.Tier != Unknown || !strings.Contains(p.Reason, "바인딩") {
		t.Fatalf("pending = %+v %v", p, err)
	}
}

func TestSyntheticLabelSyncDryRunThenApply(t *testing.T) {
	cs := cluster()
	r := &Synthetic{Client: cs, Mapping: mapping(t)}
	ctx := context.Background()
	plan, err := r.SyncPVLabels(ctx, []PVCRef{{ns, "t-l2"}, {ns, "t-l1"}}, false)
	if err != nil || len(plan) != 2 || plan[0].Applied {
		t.Fatalf("dry-run plan = %+v %v", plan, err)
	}
	if pv, _ := cs.CoreV1().PersistentVolumes().Get(ctx, "pv-l2", metav1.GetOptions{}); len(pv.Labels) != 0 {
		t.Fatal("dry-run must not modify PVs")
	}
	if _, err := r.SyncPVLabels(ctx, []PVCRef{{ns, "t-l2"}, {ns, "t-l1"}}, true); err != nil {
		t.Fatal(err)
	}
	pv, _ := cs.CoreV1().PersistentVolumes().Get(ctx, "pv-l2", metav1.GetOptions{})
	if pv.Labels[LabelTier] != "Tier1" || pv.Labels[LabelPool] != "nvmepool" || pv.Labels[LabelSource] != "synthetic" || pv.Labels[LabelLogical] != "NVME" {
		t.Fatalf("labels = %v", pv.Labels)
	}
	if pv.Spec.NFS == nil || pv.Spec.NFS.Path != "/mnt/nfs-volume/l2" || pv.Spec.StorageClassName != "storage-l2" {
		t.Fatal("label sync must not touch spec")
	}
	pv1, _ := cs.CoreV1().PersistentVolumes().Get(ctx, "pv-l1", metav1.GetOptions{})
	if pv1.Labels[LabelTier] != "Tier1" || pv1.Labels[LabelPool] != "nvmepool" || pv1.Labels[LabelLogical] != "NVME" {
		t.Fatalf("legacy L1 labels = %v", pv1.Labels)
	}
}

type memHistory struct{ recs []MoveRecord }

func (m *memHistory) Record(_ context.Context, r MoveRecord) error {
	m.recs = append(m.recs, r)
	return nil
}

func TestSyntheticMoveDryRunDefaultAndExecuteWithFold(t *testing.T) {
	cs := cluster()
	h := &memHistory{}
	w := &Synthetic{Client: cs, Mapping: mapping(t), History: h}
	ctx := context.Background()
	res, err := w.Move(ctx, MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Trigger: "test"})
	if err != nil || res.Status != StatusDryRun || res.ToTier != Tier2 || res.FromTier != Tier1 {
		t.Fatalf("dry-run = %+v %v", res, err)
	}
	if pv, _ := cs.CoreV1().PersistentVolumes().Get(ctx, "pv-l2", metav1.GetOptions{}); pv.Labels[LabelTier] != "" {
		t.Fatal("dry-run must not move")
	}
	res, err = w.Move(ctx, MoveRequest{Namespace: ns, PVC: "t-l2", Target: "S3", Trigger: "test", Execute: true})
	if err != nil || res.Status != StatusCompleted || res.ToPool != "coldpool" || res.ToTier != Tier2 || res.FoldNote != "" {
		t.Fatalf("execute legacy S3→HDD = %+v %v", res, err)
	}
	if !strings.Contains(res.Note, "물리적 데이터 이동 없음") {
		t.Fatalf("synthetic move must state no physical effect: %q", res.Note)
	}
	if pv, _ := cs.CoreV1().PersistentVolumes().Get(ctx, "pv-l2", metav1.GetOptions{}); pv.Labels[LabelPool] != "coldpool" {
		t.Fatalf("execute labels = %v", pv.Labels)
	}
	if len(h.recs) != 2 || h.recs[1].MigrationID == "" || h.recs[1].Status != StatusCompleted || h.recs[0].Status != StatusDryRun || h.recs[1].Path == "" {
		t.Fatalf("history = %+v", h.recs)
	}
	same, _ := w.Move(ctx, MoveRequest{Namespace: ns, PVC: "t-l3", Target: "L3", Execute: true})
	if same.Status != StatusNoop {
		t.Fatalf("same tier = %+v", same)
	}
}

type fakeRunner struct {
	out   map[string]string
	err   error
	calls []string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	if f.err != nil {
		return "", f.err
	}
	return f.out[cmd], nil
}

func TestLustreProviderUsesLfs(t *testing.T) {
	run := &fakeRunner{out: map[string]string{"lfs getstripe -p /lustre/agent/clstvol/pvc-a": "nvmepool\n"}}
	l := &Lustre{Client: cluster(), Mapping: mapping(t), Runner: run, PathOf: func(*corev1.PersistentVolume) string { return "/lustre/agent/clstvol/pvc-a" }}
	got, err := l.ResolvePVC(context.Background(), ns, "t-l2")
	if err != nil || got.Tier != Tier1 || got.Pool != "nvmepool" || got.Source != SourceLustre {
		t.Fatalf("lustre read = %+v %v", got, err)
	}
	res, err := l.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3"})
	if err != nil || res.Status != StatusDryRun || len(res.Commands) != 1 || res.Commands[0] != "lfs migrate -p coldpool /lustre/agent/clstvol/pvc-a" {
		t.Fatalf("lustre dry-run = %+v %v", res, err)
	}
	if len(run.calls) != 2 { // getstripe(read) + getstripe(from tier); migrate는 실행 안 함
		t.Fatalf("dry-run must not run migrate: %v", run.calls)
	}
	missing := &Lustre{Client: cluster(), Mapping: mapping(t), Runner: &fakeRunner{err: errors.New("exec: \"lfs\": executable file not found")}, PathOf: func(*corev1.PersistentVolume) string { return "/x" }}
	if r, _ := missing.ResolvePVC(context.Background(), ns, "t-l2"); r.Tier != Unknown || !strings.Contains(r.Reason, "lfs") {
		t.Fatalf("missing lfs = %+v", r)
	}
}

// TestLustreProviderRejectsMissingPath는 CSI 경로 속성이 없거나 루트 밖이면 판정을 멈추는지 검증한다.
func TestLustreProviderRejectsMissingPath(t *testing.T) {
	for _, path := range []string{"", "relative/path", "/tmp/other"} {
		run := &fakeRunner{out: map[string]string{}}
		l := &Lustre{Client: cluster(), Mapping: mapping(t), Runner: run, Root: "/lustre/agent/clstvol", PathOf: func(*corev1.PersistentVolume) string { return path }}
		got, err := l.ResolvePVC(context.Background(), ns, "t-l2")
		if err != nil || got.Tier != Unknown || got.Reason == "" || len(run.calls) != 0 {
			t.Fatalf("path %q: %+v, %v, calls=%v", path, got, err, run.calls)
		}
	}
}

// TestSyntheticLegacyPVLabels는 v2.9 PV 라벨(logical L1/L2, tier unmapped)을 2티어로 읽는지 검증한다.
func TestSyntheticLegacyPVLabels(t *testing.T) {
	objs := boundPair("old-l1", "pv-old-l1", "storage-l1", "/mnt/nfs-volume/old-l1", map[string]string{LabelTier: "unmapped", LabelLogical: "L1", LabelSource: "synthetic"})
	objs = append(objs, boundPair("old-l2", "pv-old-l2", "storage-l2", "/mnt/nfs-volume/old-l2", map[string]string{LabelTier: "Tier1", LabelPool: "nvmepool", LabelLogical: "L2", LabelSource: "synthetic"})...)
	s := &Synthetic{Client: fake.NewSimpleClientset(objs...), Mapping: mapping(t)}
	r, err := s.ResolvePVC(context.Background(), ns, "old-l1")
	if err != nil || r.Tier != Tier1 || r.Pool != "nvmepool" || r.LogicalTier != "NVME" || r.Basis != "pv-label" {
		t.Fatalf("legacy unmapped L1 = %+v, %v", r, err)
	}
	r, err = s.ResolvePVC(context.Background(), ns, "old-l2")
	if err != nil || r.Tier != Tier1 || r.Pool != "nvmepool" || r.LogicalTier != "NVME" {
		t.Fatalf("legacy L2 = %+v, %v", r, err)
	}
}
