package nodestoragestate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/storagebackend"
	"ai-storage-orchestrator/pkg/storagebackend/gluesysmock"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// recordingApplier는 writer 가 쓰려는 CR 을 기록한다.
type recordingApplier struct {
	mu   sync.Mutex
	objs []NodeStorageState
	err  error
}

func (r *recordingApplier) Apply(_ context.Context, obj NodeStorageState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.objs = append(r.objs, obj)
	return r.err
}

func nodes(names ...string) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) { return names, nil }
}

func stubAdapter(t *testing.T) storagebackend.Adapter {
	t.Helper()
	a, err := storagebackend.NewStub("../storagebackend/testdata/stub-fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestWriterStubWritesMissingStatus(t *testing.T) {
	ap := &recordingApplier{}
	now := time.Date(2026, 10, 27, 1, 2, 3, 0, time.UTC)
	w := &Writer{Adapter: stubAdapter(t), Nodes: nodes("worker-1", "worker-2"), Applier: ap, Now: func() time.Time { return now }}
	n, err := w.SyncOnce(context.Background())
	if err != nil || n != 2 || len(ap.objs) != 2 {
		t.Fatalf("SyncOnce = %d, %v; objs %d", n, err, len(ap.objs))
	}
	for i, name := range []string{"worker-1", "worker-2"} {
		o := ap.objs[i]
		if o.Name != name || o.Spec.NodeName != name || o.APIVersion != APIVersion || o.Kind != Kind {
			t.Fatalf("object identity: %+v", o)
		}
		st := o.Status
		if st.Provider != "stub" || st.Source != "stub" {
			t.Fatalf("provider/source: %+v", st)
		}
		if st.Quality.StorageNodeID != "missing" || st.Quality.RackID != "missing" || len(st.Tiers) != 0 {
			t.Fatalf("stub must be quality=missing with no tiers: %+v", st)
		}
		if !strings.Contains(st.Reason, "Gluesys API 미수령") {
			t.Fatalf("reason: %q", st.Reason)
		}
		if st.ObservedAt == nil || st.ObservedAt.IsZero() {
			t.Fatalf("observedAt must be set")
		}
	}
}

func TestWriterNoneWritesMissingWithReason(t *testing.T) {
	ap := &recordingApplier{}
	w := &Writer{Adapter: storagebackend.NewNone(), Nodes: nodes("n1"), Applier: ap}
	if _, err := w.SyncOnce(context.Background()); err != nil {
		t.Fatalf("not-connected is a reported state, not a writer error: %v", err)
	}
	st := ap.objs[0].Status
	if st.Provider != "none" || st.Source != "none" || st.Quality.RackID != "missing" || len(st.Tiers) != 0 {
		t.Fatalf("none status: %+v", st)
	}
	if !strings.Contains(st.Reason, "no storage backend adapter configured") {
		t.Fatalf("reason: %q", st.Reason)
	}
}

func TestWriterMantaFSReasonNotImplemented(t *testing.T) {
	ap := &recordingApplier{}
	w := &Writer{Adapter: storagebackend.NewMantaFS(""), Nodes: nodes("n1"), Applier: ap}
	if _, err := w.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := ap.objs[0].Status
	if st.Provider != "mantafs" || st.Source != "none" || !strings.Contains(st.Reason, "not implemented") {
		t.Fatalf("mantafs status: %+v", st)
	}
}

// seqAdapter는 첫 조회만 실측을 주고 다음은 실패한다.
type seqAdapter struct{ calls int }

func (s *seqAdapter) Name() string { return "lustre" }
func (s *seqAdapter) Capabilities() storagebackend.Capabilities {
	return storagebackend.Capabilities{Adapter: "lustre"}
}
func (s *seqAdapter) TierOf(context.Context, storagebackend.Volume) (storagebackend.TierInfo, error) {
	return storagebackend.TierInfo{}, errors.New("unused")
}
func (s *seqAdapter) VolumeIO(context.Context, storagebackend.Volume) (storagebackend.IOStats, error) {
	return storagebackend.IOStats{}, errors.New("unused")
}
func (s *seqAdapter) Hint(context.Context, storagebackend.HintRequest) (storagebackend.HintResult, error) {
	return storagebackend.HintResult{}, errors.New("unused")
}
func (s *seqAdapter) QueryNodeStorage(context.Context, string) (storagebackend.NodeStorage, error) {
	s.calls++
	if s.calls > 1 {
		return storagebackend.NodeStorage{}, errors.New("lfs failed")
	}
	total, free := int64(10), int64(4)
	return storagebackend.NodeStorage{Source: storagebackend.SourceBackend, Tiers: []storagebackend.TierStorage{{
		Tier: "NVME", CapacityBytes: &total, FreeBytes: &free,
		Quality: storagebackend.TierQuality{CapacityBytes: storagebackend.QualityMeasured, FreeBytes: storagebackend.QualityMeasured},
	}}}, nil
}

func TestWriterKeepsLastMeasuredOnQueryFailure(t *testing.T) {
	ap := &recordingApplier{}
	w := &Writer{Adapter: &seqAdapter{}, Nodes: nodes("gpu-node1"), Applier: ap, Logf: func(string, ...interface{}) {}}
	if n, err := w.SyncOnce(context.Background()); err != nil || n != 1 || len(ap.objs) != 1 {
		t.Fatalf("first sync n=%d err=%v objs=%d", n, err, len(ap.objs))
	}
	if n, err := w.SyncOnce(context.Background()); err != nil || n != 0 || len(ap.objs) != 1 {
		t.Fatalf("failed sync must not overwrite the CR: n=%d err=%v objs=%d", n, err, len(ap.objs))
	}
	if ap.objs[0].Status.Source != "backend" || *ap.objs[0].Status.Tiers[0].CapacityBytes != 10 {
		t.Fatalf("kept status %+v", ap.objs[0].Status)
	}
}

func TestWriterPushOnlyDoesNotWrite(t *testing.T) {
	ap := &recordingApplier{}
	w := &Writer{Adapter: storagebackend.NewPushOnly(), Nodes: nodes("n1"), Applier: ap}
	n, err := w.SyncOnce(context.Background())
	if err != nil || n != 0 || len(ap.objs) != 0 {
		t.Fatalf("push poll must not write: n=%d err=%v objs=%d", n, err, len(ap.objs))
	}
}

func TestWriterApplyErrorIsReported(t *testing.T) {
	ap := &recordingApplier{err: errors.New("forbidden")}
	w := &Writer{Adapter: storagebackend.NewNone(), Nodes: nodes("n1", "n2"), Applier: ap}
	n, err := w.SyncOnce(context.Background())
	if err == nil || n != 0 || len(ap.objs) != 2 {
		t.Fatalf("apply errors must be returned (n=%d err=%v)", n, err)
	}
}

func TestEnabledAndIntervalDefaults(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if Enabled(env(nil)) || Enabled(env(map[string]string{EnvEnabled: "false"})) || Enabled(env(map[string]string{EnvEnabled: "yes-please"})) {
		t.Fatalf("switch must default off")
	}
	if !Enabled(env(map[string]string{EnvEnabled: "true"})) {
		t.Fatalf("true must enable")
	}
	if d, err := Interval(env(nil)); err != nil || d != 60*time.Second {
		t.Fatalf("default interval = %v, %v", d, err)
	}
	if d, err := Interval(env(map[string]string{EnvInterval: "15s"})); err != nil || d != 15*time.Second {
		t.Fatalf("interval = %v, %v", d, err)
	}
	for _, bad := range []string{"abc", "0s", "-1m"} {
		if _, err := Interval(env(map[string]string{EnvInterval: bad})); err == nil {
			t.Fatalf("bad interval %q must be an error", bad)
		}
	}
}

// 스위치 꺼짐: dynamic client 에 아무 요청도 가지 않는다(CR 쓰기 없음).
func TestStartSwitchOffNoWrites(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{GVR: "NodeStorageStateList"})
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, err := StartFromEnv(ctx, func(string) string { return "" }, storagebackend.NewNone(), kube, dyn, nil)
	if err != nil || started {
		t.Fatalf("switch off must not start (started=%v err=%v)", started, err)
	}
	time.Sleep(50 * time.Millisecond)
	if a := dyn.Actions(); len(a) != 0 {
		t.Fatalf("switch off must not touch the CR: %v", a)
	}
	if a := kube.Actions(); len(a) != 0 {
		t.Fatalf("switch off must not list nodes: %v", a)
	}
}

// 켜짐: 노드마다 spec apply → status apply(server-side apply, field manager).
func TestStartSwitchOnServerSideApply(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{GVR: "NodeStorageStateList"})
	var mu sync.Mutex
	var patches []k8stesting.PatchAction
	dyn.PrependReactor("patch", Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		patches = append(patches, a.(k8stesting.PatchAction))
		return true, nil, nil
	})
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := map[string]string{EnvEnabled: "true", EnvInterval: "1h"}
	started, err := StartFromEnv(ctx, func(k string) string { return env[k] }, stubAdapter(t), kube, dyn, nil)
	if err != nil || !started {
		t.Fatalf("switch on must start (started=%v err=%v)", started, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(patches)
		mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(patches) != 2 {
		t.Fatalf("want spec+status apply, got %d patches", len(patches))
	}
	if patches[0].GetSubresource() != "" || patches[1].GetSubresource() != "status" {
		t.Fatalf("subresources: %q, %q", patches[0].GetSubresource(), patches[1].GetSubresource())
	}
	for _, p := range patches {
		if string(p.GetPatchType()) != "application/apply-patch+yaml" || p.GetName() != "n1" {
			t.Fatalf("patch must be server-side apply on n1: %s %s", p.GetPatchType(), p.GetName())
		}
	}
	var body map[string]interface{}
	if err := json.Unmarshal(patches[1].GetPatch(), &body); err != nil {
		t.Fatal(err)
	}
	st := body["status"].(map[string]interface{})
	if st["source"] != "stub" || st["provider"] != "stub" || st["quality"].(map[string]interface{})["rack_id"] != "missing" {
		t.Fatalf("status body: %v", st)
	}
}

// CRD 사본이 정본과 바이트 동일한지(스케줄러 사본과 같은 sha256).
const crdSHA256 = "52e4767f7998b38f91970cb47e557215790b683ec676e500709c95cb381dda9c"

func TestCRDCopyChecksum(t *testing.T) {
	b, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != crdSHA256 {
		t.Fatalf("CRD copy changed (sha256 %s); update the scheduler and kit copies and both tests together", got)
	}
}

// gluesys-mock 답은 source=mock·provider=mock·quality=mock 으로 CR 에 쓴다(CRD enum 에 mock 추가, 세 사본 동시 갱신).
// 스케줄러는 개발 스위치 SCHEDULER_ALLOW_MOCK_STORAGE=true 일 때만 이 값을 쓴다.
func TestWriterGluesysMockWritesSourceMock(t *testing.T) {
	srv := httptest.NewServer(gluesysmock.NewServer(gluesysmock.DefaultFixture(), nil))
	defer srv.Close()
	a, err := storagebackend.NewGluesysMock(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ap := &recordingApplier{}
	var lines []string
	now := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	w := &Writer{Adapter: a, Nodes: nodes("worker-1"), Applier: ap, Now: func() time.Time { return now },
		Logf: func(f string, args ...interface{}) { lines = append(lines, fmt.Sprintf(f, args...)) }}
	n, err := w.SyncOnce(context.Background())
	if err != nil || n != 1 || len(ap.objs) != 1 {
		t.Fatalf("mock answer must be applied: n=%d err=%v objs=%d", n, err, len(ap.objs))
	}
	st := ap.objs[0].Status
	if st.Source != storagebackend.SourceMock || st.Provider != ProviderMock || st.ObservedAt == nil || len(st.Tiers) != 2 {
		t.Fatalf("status: %+v", st)
	}
	for _, tr := range st.Tiers {
		for field, q := range map[string]string{"capacity_bytes": tr.Quality.CapacityBytes, "free_bytes": tr.Quality.FreeBytes} {
			if q != storagebackend.QualityMock && q != storagebackend.QualityMissing {
				t.Fatalf("tier %s %s quality=%q (want mock or missing)", tr.Tier, field, q)
			}
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "provider=mock source=mock measured=false written=true") {
		t.Fatalf("log lines %q", lines)
	}
}

// CR 에 쓰는 provider·source·quality 는 모두 CRD enum 안의 값이어야 한다(mock 포함).
func TestWriterMockValuesWithinCRDEnums(t *testing.T) {
	b, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, want := range []string{"enum: [none, stub, mantafs, flexa, mock, lustre, gluesys-api, push]", "enum: [none, stub, backend, mock]", "enum: [measured, estimated, missing, mock]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("CRD missing %q", want)
		}
	}
	for _, forbidden := range []string{"gluesys-mock", "SCHEDULER_ALLOW_MOCK_STORAGE", "STORAGE_BACKEND_MOCK_AS_MEASURED"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("CRD (shipped in the field kit) must not contain %q", forbidden)
		}
	}
}
