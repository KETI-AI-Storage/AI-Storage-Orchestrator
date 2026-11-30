package ketiinfo

import (
	"context"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// fakeWriter는 Redis 연산을 기록한다.
type fakeWriter struct {
	calls  []string
	hashes map[string]map[string]string
	index  map[string][]string
	// failHSet 이 true 면 HSET 이 실패한다.
	failHSet bool
	closed   int
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{hashes: map[string]map[string]string{}, index: map[string][]string{}}
}

func (f *fakeWriter) Ping(context.Context) error { f.calls = append(f.calls, "PING"); return nil }

func (f *fakeWriter) HSet(_ context.Context, key string, fields map[string]string) error {
	if f.failHSet {
		return fmt.Errorf("NOPERM")
	}
	f.calls = append(f.calls, "HSET "+key)
	f.hashes[key] = fields
	return nil
}

func (f *fakeWriter) Del(_ context.Context, keys ...string) error {
	f.calls = append(f.calls, "DEL "+strings.Join(keys, " "))
	for _, k := range keys {
		delete(f.hashes, k)
	}
	return nil
}

func (f *fakeWriter) ZAdd(_ context.Context, key string, score int64, member string) error {
	f.calls = append(f.calls, fmt.Sprintf("ZADD %s %d %s", key, score, member))
	for _, m := range f.index[key] {
		if m == member {
			return nil
		}
	}
	f.index[key] = append(f.index[key], member)
	return nil
}

func (f *fakeWriter) ZRem(_ context.Context, key string, members ...string) error {
	f.calls = append(f.calls, "ZREM "+key+" "+strings.Join(members, " "))
	var kept []string
	for _, m := range f.index[key] {
		drop := false
		for _, x := range members {
			if m == x {
				drop = true
			}
		}
		if !drop {
			kept = append(kept, m)
		}
	}
	f.index[key] = kept
	return nil
}

func (f *fakeWriter) Expire(_ context.Context, key string, ttl time.Duration) error {
	f.calls = append(f.calls, fmt.Sprintf("EXPIRE %s %d", key, int64(ttl/time.Second)))
	return nil
}

func (f *fakeWriter) ZRange(_ context.Context, key string) ([]string, error) {
	f.calls = append(f.calls, "ZRANGE "+key)
	return append([]string(nil), f.index[key]...), nil
}

func (f *fakeWriter) ZRemRangeByScore(_ context.Context, key, min, max string) (int64, error) {
	f.calls = append(f.calls, fmt.Sprintf("ZREMRANGEBYSCORE %s %s %s", key, min, max))
	return 0, nil
}

func (f *fakeWriter) Close() error { f.closed++; return nil }

func (f *fakeWriter) saw(want string) bool {
	for _, c := range f.calls {
		if c == want {
			return true
		}
	}
	return false
}

func (f *fakeWriter) sawPrefix(p string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}

var syncNow = time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)

func testOptions() Options {
	return Options{
		Enabled: true, Redis: Config{Addr: "127.0.0.1:0"},
		DatasetLabel: "ai-storage.keti.re.kr/dataset", LustreSCs: []string{"flexa-sc-lustre"},
		StageSelector: "ai-storage.keti.io/part-of=kubeflow-pipeline",
		Interval:      30 * time.Second, StageTTL: 30 * 24 * time.Hour, LustreRoot: "/clstvol/k8s",
	}
}

func newTestPublisher(t *testing.T, objs ...interface{}) (*Publisher, *fakeWriter) {
	t.Helper()
	var runtimeObjs []interface{}
	runtimeObjs = append(runtimeObjs, objs...)
	kube := fake.NewSimpleClientset(toRuntime(runtimeObjs)...)
	w := newFakeWriter()
	p := NewPublisher(kube, testOptions(), func(context.Context) (Writer, error) { return w, nil },
		log.New(&strings.Builder{}, "", 0))
	p.now = func() time.Time { return syncNow }
	return p, w
}

func pvc(ns, name, sc, pv string, phase corev1.PersistentVolumeClaimPhase, labeled bool) *corev1.PersistentVolumeClaim {
	l := map[string]string{}
	if labeled {
		l["ai-storage.keti.re.kr/dataset"] = "true"
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: l},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &sc, VolumeName: pv},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

func stagePod(name, jobID, stage, wfUID string, phase corev1.PodPhase, created time.Time, finished *time.Time) *corev1.Pod {
	ann := map[string]string{}
	if jobID != "" {
		ann[lustreJobIDAnnotation] = jobID
	}
	if stage != "" {
		ann[stageIDAnnotation] = stage
	}
	if wfUID != "" {
		ann[workflowUIDAnnotation] = wfUID
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubeflow-user-example-com", Annotations: ann,
			Labels:            map[string]string{"ai-storage.keti.io/part-of": "kubeflow-pipeline"},
			CreationTimestamp: metav1.NewTime(created)},
		Status: corev1.PodStatus{Phase: phase, StartTime: &metav1.Time{Time: created}},
	}
	if finished != nil {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(*finished)}},
		}}
	}
	return p
}

func TestDatasetRecordedForLustreBoundPVC(t *testing.T) {
	p, w := newTestPublisher(t, pvc("ns1", "train-data", "flexa-sc-lustre", "pv-abc", corev1.ClaimBound, true))
	if err := p.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	h := w.hashes["keti:dataset:pv-abc"]
	if h == nil {
		t.Fatalf("데이터셋 기록이 없다: %v", w.calls)
	}
	for k, want := range map[string]string{
		"namespace": "ns1", "pvc": "train-data", "pv_name": "pv-abc",
		"lustre_path": "/clstvol/k8s/ns1/pv-abc", "updated_at": "2026-11-25T03:00:00Z",
	} {
		if h[k] != want {
			t.Fatalf("필드 %s = %q, want %q", k, h[k], want)
		}
	}
	if !w.saw(fmt.Sprintf("ZADD keti:index:datasets %d pv-abc", syncNow.Unix())) {
		t.Fatalf("색인 등록이 없다: %v", w.calls)
	}
	if w.closed != 1 {
		t.Fatalf("연결을 닫지 않았다: %d", w.closed)
	}
}

func TestDatasetSkippedForNonLustreOrUnbound(t *testing.T) {
	p, w := newTestPublisher(t,
		pvc("ns1", "a", "storage-nvme", "pv-nvme", corev1.ClaimBound, true),          // Lustre 계열 아님
		pvc("ns1", "b", "flexa-sc-lustre", "", corev1.ClaimPending, true),            // Bound 아님
		pvc("ns1", "c", "flexa-sc-lustre", "pv-unlabeled", corev1.ClaimBound, false), // 라벨 없음
	)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(w.hashes) != 0 {
		t.Fatalf("기록이 생겼다: %v", w.hashes)
	}
	if w.sawPrefix("HSET keti:dataset:") {
		t.Fatalf("HSET 을 보냈다: %v", w.calls)
	}
}

func TestDatasetPrefixPatternStorageClass(t *testing.T) {
	p, w := newTestPublisher(t, pvc("ns1", "a", "flexa-sc-lustre-nvme", "pv-1", corev1.ClaimBound, true))
	p.opts.LustreSCs = []string{"flexa-sc-*"}
	if err := p.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if w.hashes["keti:dataset:pv-1"] == nil {
		t.Fatalf("접두 패턴이 안 맞았다: %v", w.calls)
	}
}

func TestDatasetDeletionCleansKeyAndIndex(t *testing.T) {
	p, w := newTestPublisher(t, pvc("ns1", "train-data", "flexa-sc-lustre", "pv-abc", corev1.ClaimBound, true))
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// PVC 가 사라진 상황: 새 publisher(같은 Redis 상태)로 빈 클러스터를 돌린다.
	kube := fake.NewSimpleClientset()
	p2 := NewPublisher(kube, testOptions(), func(context.Context) (Writer, error) { return w, nil }, log.New(&strings.Builder{}, "", 0))
	p2.now = func() time.Time { return syncNow }
	if err := p2.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !w.saw("DEL keti:dataset:pv-abc") || !w.saw("ZREM keti:index:datasets pv-abc") {
		t.Fatalf("삭제 정리가 없다: %v", w.calls)
	}
	if w.hashes["keti:dataset:pv-abc"] != nil {
		t.Fatal("해시가 남았다")
	}
}

func TestStageRunningThenFinished(t *testing.T) {
	start := syncNow.Add(-5 * time.Minute)
	p, w := newTestPublisher(t, stagePod("train-0", "keti-tr-abc", "train", "wf-uid-1", corev1.PodRunning, start, nil))
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	key := "keti:stage:keti-tr-abc:train"
	h := w.hashes[key]
	if h == nil {
		t.Fatalf("단계 기록이 없다: %v", w.calls)
	}
	if h["job_name"] != "keti-tr-abc" || h["workflow_uid"] != "wf-uid-1" || h["stage_id"] != "train" || h["stage_name"] != "train" {
		t.Fatalf("필드가 다르다: %+v", h)
	}
	if h["started_at"] != start.Format(time.RFC3339) || h["finished_at"] != "" {
		t.Fatalf("진행 중 시각이 다르다: %+v", h)
	}
	if !w.saw(fmt.Sprintf("EXPIRE %s %d", key, int64(30*24*time.Hour/time.Second))) {
		t.Fatalf("EXPIRE 30일이 없다: %v", w.calls)
	}
	if !w.saw(fmt.Sprintf("ZADD keti:index:stages %d keti-tr-abc:train", syncNow.Unix())) {
		t.Fatalf("색인 멤버 형식이 다르다: %v", w.calls)
	}
	// 끝난 뒤: finished_at 이 채워진다.
	fin := syncNow.Add(-1 * time.Minute)
	kube := fake.NewSimpleClientset(stagePod("train-0", "keti-tr-abc", "train", "wf-uid-1", corev1.PodSucceeded, start, &fin))
	p.kube = kube
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := w.hashes[key]["finished_at"]; got != fin.Format(time.RFC3339) {
		t.Fatalf("finished_at = %q, want %q", got, fin.Format(time.RFC3339))
	}
}

// 한 워크플로(job_name) 안의 여러 단계가 각각 남아야 한다 — 덮어쓰기 금지.
func TestMultipleStagesOfSameJobCoexist(t *testing.T) {
	t0 := syncNow.Add(-10 * time.Minute)
	p, w := newTestPublisher(t,
		stagePod("pre-0", "keti-tr-abc", "preprocess", "wf-1", corev1.PodSucceeded, t0, &t0),
		stagePod("train-0", "keti-tr-abc", "train", "wf-1", corev1.PodRunning, t0.Add(time.Minute), nil),
	)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"keti:stage:keti-tr-abc:preprocess", "keti:stage:keti-tr-abc:train"} {
		if w.hashes[k] == nil {
			t.Fatalf("%s 가 없다(덮어썼다): %v", k, w.calls)
		}
	}
	if len(w.index[StageIndexKey]) != 2 {
		t.Fatalf("색인 멤버 = %v, want 2개", w.index[StageIndexKey])
	}
}

// 병렬 단계는 시각이 겹쳐도 그대로 남는다.
func TestParallelStagesBothRecorded(t *testing.T) {
	t0 := syncNow.Add(-3 * time.Minute)
	p, w := newTestPublisher(t,
		stagePod("fan-a", "keti-tr-abc", "fan.a", "wf-1", corev1.PodRunning, t0, nil),
		stagePod("fan-b", "keti-tr-abc", "fan.b", "wf-1", corev1.PodRunning, t0, nil),
	)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, b := w.hashes["keti:stage:keti-tr-abc:fan.a"], w.hashes["keti:stage:keti-tr-abc:fan.b"]
	if a == nil || b == nil {
		t.Fatalf("병렬 단계가 둘 다 남지 않았다: %v", w.calls)
	}
	if a["started_at"] != b["started_at"] {
		t.Fatalf("같은 시각이어야 한다: %q %q", a["started_at"], b["started_at"])
	}
}

// 재시도로 같은 stage_id 파드가 여러 번 뜨면 마지막 시도 기준으로 갱신한다.
func TestRetryUsesLatestAttempt(t *testing.T) {
	first := syncNow.Add(-20 * time.Minute)
	second := syncNow.Add(-5 * time.Minute)
	firstFin := first.Add(time.Minute)
	p, w := newTestPublisher(t,
		stagePod("train-0", "keti-tr-abc", "train", "wf-1", corev1.PodFailed, first, &firstFin),
		stagePod("train-1", "keti-tr-abc", "train", "wf-1", corev1.PodRunning, second, nil),
	)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := w.hashes["keti:stage:keti-tr-abc:train"]
	if h == nil {
		t.Fatalf("기록이 없다: %v", w.calls)
	}
	if h["started_at"] != second.Format(time.RFC3339) {
		t.Fatalf("started_at = %q, want 마지막 시도 %q", h["started_at"], second.Format(time.RFC3339))
	}
	if h["finished_at"] != "" {
		t.Fatalf("마지막 시도는 진행 중이므로 빈 값이어야 한다: %q", h["finished_at"])
	}
	if n := len(w.index[StageIndexKey]); n != 1 {
		t.Fatalf("색인 멤버 %d개, want 1(같은 단계)", n)
	}
}

func TestStageIDNormalization(t *testing.T) {
	cases := map[string]string{
		"train":            "train",
		"wf.step(0)":       "wf.step_0_",
		"a:b c":            "a_b_c",
		"keti/train stage": "keti_train_stage",
		"ok-name_1.2":      "ok-name_1.2",
	}
	for in, want := range cases {
		if got := NormalizeStageID(in); got != want {
			t.Fatalf("NormalizeStageID(%q) = %q, want %q", in, got, want)
		}
	}
	if NormalizeStageID("   ") != "" {
		t.Fatal("빈 값은 빈 문자열이어야 한다")
	}
	long := strings.Repeat("x", 200)
	got := NormalizeStageID(long)
	if len(got) != stageIDMaxLen {
		t.Fatalf("긴 값 길이 = %d, want %d", len(got), stageIDMaxLen)
	}
	if NormalizeStageID(long+"y") == got {
		t.Fatal("다른 원문이 같은 키로 줄었다")
	}
}

// 정규화한 키에 원문이 stage_name 으로 남는다.
func TestStageNameKeepsOriginal(t *testing.T) {
	t0 := syncNow.Add(-time.Minute)
	p, w := newTestPublisher(t, stagePod("s", "keti-tr-abc", "wf.step(0)", "wf-1", corev1.PodRunning, t0, nil))
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := w.hashes["keti:stage:keti-tr-abc:wf.step_0_"]
	if h == nil {
		t.Fatalf("정규화된 키가 없다: %v", w.calls)
	}
	if h["stage_name"] != "wf.step(0)" || h["stage_id"] != "wf.step_0_" {
		t.Fatalf("원문/정규화 값이 다르다: %+v", h)
	}
}

func TestStageSkippedWithoutJobIDOrStage(t *testing.T) {
	t0 := syncNow.Add(-time.Minute)
	noJob := stagePod("a", "", "train", "wf-1", corev1.PodRunning, t0, nil)
	noStage := stagePod("b", "keti-tr-abc", "", "wf-1", corev1.PodRunning, t0, nil)
	p, w := newTestPublisher(t, noJob, noStage)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.sawPrefix("HSET keti:stage:") {
		t.Fatalf("식별자가 없는데 기록했다: %v", w.calls)
	}
}

// 단계 애노테이션이 없으면 소유 Job 이름으로 떨어진다(재시도해도 같은 값).
func TestStageFallsBackToJobNameAnnotation(t *testing.T) {
	t0 := syncNow.Add(-time.Minute)
	pod := stagePod("b", "keti-tr-abc", "", "wf-1", corev1.PodRunning, t0, nil)
	pod.Annotations[jobNameAnnotation] = "training-job"
	p, w := newTestPublisher(t, pod)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.hashes["keti:stage:keti-tr-abc:training-job"] == nil {
		t.Fatalf("Job 이름 대체가 안 됐다: %v", w.calls)
	}
}

func TestStageIndexPrunedByAge(t *testing.T) {
	p, w := newTestPublisher(t)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cutoff := syncNow.Add(-30 * 24 * time.Hour).Unix()
	want := fmt.Sprintf("ZREMRANGEBYSCORE %s -inf %d", StageIndexKey, cutoff)
	if !w.saw(want) {
		t.Fatalf("%q 가 없다: %v", want, w.calls)
	}
}

// 바뀌지 않은 기록은 다시 쓰지 않는다(Redis 부하·색인 점수 흔들림 방지).
func TestUnchangedRecordsAreNotRewritten(t *testing.T) {
	t0 := syncNow.Add(-time.Minute)
	p, w := newTestPublisher(t,
		pvc("ns1", "train-data", "flexa-sc-lustre", "pv-abc", corev1.ClaimBound, true),
		stagePod("train-0", "keti-tr-abc", "train", "wf-1", corev1.PodRunning, t0, nil),
	)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := len(w.calls)
	if err := p.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range w.calls[first:] {
		if strings.HasPrefix(c, "HSET") {
			t.Fatalf("바뀌지 않았는데 다시 썼다: %v", w.calls[first:])
		}
	}
}

// Redis 가 죽어 있어도 오류만 돌려주고 패닉하지 않는다.
func TestDialFailureIsErrorOnly(t *testing.T) {
	kube := fake.NewSimpleClientset()
	p := NewPublisher(kube, testOptions(), func(context.Context) (Writer, error) {
		return nil, fmt.Errorf("접속 실패")
	}, log.New(&strings.Builder{}, "", 0))
	if err := p.Sync(context.Background()); err == nil {
		t.Fatal("오류여야 한다")
	}
}

// 쓰기 실패는 카운터로 남고 다른 기록을 막지 않는다.
func TestWriteFailureCountedNotFatal(t *testing.T) {
	p, w := newTestPublisher(t, pvc("ns1", "a", "flexa-sc-lustre", "pv-1", corev1.ClaimBound, true))
	w.failHSet = true
	err := p.Sync(context.Background())
	if err == nil {
		t.Fatal("실패를 알려야 한다")
	}
	if p.WriteErrors == 0 {
		t.Fatal("쓰기 실패 카운터가 0이다")
	}
}

func TestOptionsFromEnvDefaults(t *testing.T) {
	o := OptionsFromEnv(func(string) string { return "" })
	if o.Enabled || o.Active() {
		t.Fatal("기본값은 off 여야 한다")
	}
	if o.DatasetLabel != "ai-storage.keti.re.kr/dataset" {
		t.Fatalf("데이터셋 라벨 기본값 = %q", o.DatasetLabel)
	}
	if len(o.LustreSCs) != 1 || o.LustreSCs[0] != "flexa-sc-lustre" {
		t.Fatalf("SC 기본값 = %v", o.LustreSCs)
	}
	if o.StageSelector != "ai-storage.keti.io/part-of=kubeflow-pipeline" {
		t.Fatalf("셀렉터 기본값 = %q", o.StageSelector)
	}
	if o.Interval != 30*time.Second || o.StageTTL != 30*24*time.Hour || o.Redis.Timeout != 3*time.Second {
		t.Fatalf("기본값이 다르다: %+v", o)
	}
	if o.LustreRoot != "/clstvol/k8s" {
		t.Fatalf("Lustre 경로 기본값 = %q", o.LustreRoot)
	}
}

func TestOptionsStringMasksPassword(t *testing.T) {
	o := testOptions()
	o.Redis.Password = "dummy-not-a-real-secret"
	if strings.Contains(o.String(), "dummy-not-a-real-secret") {
		t.Fatalf("비밀번호가 노출됐다: %s", o.String())
	}
	if !strings.Contains(o.String(), "password=set") {
		t.Fatalf("설정 여부 표시가 없다: %s", o.String())
	}
}

func TestStartFromEnvOffDoesNothing(t *testing.T) {
	kube := fake.NewSimpleClientset()
	if _, started := StartFromEnv(context.Background(), func(string) string { return "" }, kube, log.New(&strings.Builder{}, "", 0)); started {
		t.Fatal("off 인데 띄웠다")
	}
}

// toRuntime은 시험 객체를 fake clientset 인자로 바꾼다.
func toRuntime(objs []interface{}) []runtime.Object {
	out := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		if ro, ok := o.(runtime.Object); ok {
			out = append(out, ro)
		}
	}
	return out
}

// 기록기는 PV(클러스터 자원) API 를 호출하지 않는다 — lustre_path 의 PV 이름은 PVC spec.volumeName 에서 온다.
// 오케스트레이터 ClusterRole 에 persistentvolumes 권한이 없으므로(키트 ai-storage-rbac.yaml) 이 가정을 시험으로 고정한다.
func TestPublisherNeverCallsPersistentVolumeAPI(t *testing.T) {
	t0 := syncNow.Add(-time.Minute)
	kube := fake.NewSimpleClientset(
		pvc("ns1", "train-data", "flexa-sc-lustre", "pv-abc", corev1.ClaimBound, true),
		stagePod("train-0", "keti-tr-abc", "train", "wf-1", corev1.PodRunning, t0, nil),
	)
	kube.PrependReactor("*", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		t.Fatalf("PV API 를 호출했다(%s) — RBAC 에 없는 권한이다", action.GetVerb())
		return false, nil, nil
	})
	w := newFakeWriter()
	p := NewPublisher(kube, testOptions(), func(context.Context) (Writer, error) { return w, nil }, log.New(&strings.Builder{}, "", 0))
	p.now = func() time.Time { return syncNow }
	if err := p.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	// 호출한 자원은 PVC·Pod 뿐이어야 한다(권한 요구를 좁게 유지).
	for _, a := range kube.Actions() {
		switch a.GetResource().Resource {
		case "persistentvolumeclaims", "pods":
		default:
			t.Fatalf("예상하지 못한 자원 호출: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
		if a.GetVerb() != "list" {
			t.Fatalf("list 이외의 호출: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
	if w.hashes["keti:dataset:pv-abc"]["pv_name"] != "pv-abc" {
		t.Fatalf("PV 이름을 PVC spec 에서 가져오지 못했다: %+v", w.hashes["keti:dataset:pv-abc"])
	}
}

// 켜도 주소가 없으면 띄우지 않는다(접속 시도 없음).
func TestStartFromEnvRequiresAddr(t *testing.T) {
	kube := fake.NewSimpleClientset()
	env := map[string]string{"KETI_INFO_ENABLED": "true"}
	if _, started := StartFromEnv(context.Background(), func(k string) string { return env[k] }, kube, log.New(&strings.Builder{}, "", 0)); started {
		t.Fatal("주소가 없는데 띄웠다")
	}
	// 끄면 주소가 있어도 띄우지 않는다.
	env = map[string]string{"KETI_INFO_REDIS_ADDR": "127.0.0.1:6379"}
	if _, started := StartFromEnv(context.Background(), func(k string) string { return env[k] }, kube, log.New(&strings.Builder{}, "", 0)); started {
		t.Fatal("off 인데 띄웠다")
	}
	// off 면 쿠버네티스 API 도 건드리지 않는다.
	if len(kube.Actions()) != 0 {
		t.Fatalf("off 인데 API 를 호출했다: %v", kube.Actions())
	}
}
