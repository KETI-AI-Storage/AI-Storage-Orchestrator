package ioobserve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func TestParseVolumeSpecsAndAnnotations(t *testing.T) {
	v, err := ParseVolumeSpecs(`[{"pvc":"ai-storage-tier-nvme","mount_path":"/tier-nvme"}]`)
	if err != nil || len(v) != 1 || v[0].MountPath != "/tier-nvme" {
		t.Fatalf("specs = %v %v", v, err)
	}
	if v, err := ParseVolumeSpecs(""); err != nil || v != nil {
		t.Fatal("empty annotation = no volumes")
	}
	a := ParseDownwardAnnotations("keti.apollo/trace-id=\"tr-1\"\nworkflows.argoproj.io/node-name=\"wf.train\"\n")
	if a["keti.apollo/trace-id"] != "tr-1" || a["workflows.argoproj.io/node-name"] != "wf.train" {
		t.Fatalf("ann = %v", a)
	}
}

func TestReadProcIOSkipsSelfAndPause(t *testing.T) {
	root := t.TempDir()
	mk := func(pid, rchar string) {
		_ = os.MkdirAll(filepath.Join(root, pid), 0o755)
		_ = os.WriteFile(filepath.Join(root, pid, "io"), []byte("rchar: "+rchar+"\nwchar: 0\nsyscr: 0\nsyscw: 0\nread_bytes: 0\nwrite_bytes: 0\ncancelled_write_bytes: 0\n"), 0o644)
	}
	mk("1", "999") // pause
	_ = os.WriteFile(filepath.Join(root, "1", "comm"), []byte("pause\n"), 0o644)
	mk("2", "1000") // shareProcessNamespace 미설정 시 pid 1이 아닌 워크로드도 포함돼야 한다
	_ = os.WriteFile(filepath.Join(root, "2", "comm"), []byte("python3\n"), 0o644)
	mk("7", "10") // self
	mk("20", "100")
	mk("21", "50")
	p, reason := readProcIO(root, 7)
	if p == nil || p.RChar != 1150 || reason != "" {
		t.Fatalf("procio = %+v %q", p, reason)
	}
	empty := t.TempDir()
	if p, r := readProcIO(empty, 7); p != nil || r == "" {
		t.Fatal("no workload processes must give a reason")
	}
}

func TestSidecarRunPostsFinalSnapshotOnShutdown(t *testing.T) {
	var got []types.StorageSnapshotV1
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s types.StorageSnapshotV1
		_ = json.NewDecoder(r.Body).Decode(&s)
		got = append(got, s)
		w.WriteHeader(http.StatusCreated)
	}))
	defer orch.Close()
	vol := t.TempDir()
	_ = os.WriteFile(filepath.Join(vol, "f"), make([]byte, 100), 0o644)
	cfg := SidecarConfig{
		Identity: Identity{TraceID: "tr-x", PodUID: "u", Namespace: "ns", PodName: "p", Node: "n", Volumes: []VolumeSpec{{PVC: "pvc-a", MountPath: vol}}},
		ProcRoot: t.TempDir(), AgentURL: "http://127.0.0.1:1", OrchURL: orch.URL, Window: time.Hour, HTTP: &http.Client{Timeout: time.Second},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { cfg.Run(ctx); close(done) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done
	if len(got) != 1 {
		t.Fatalf("snapshots = %d", len(got))
	}
	s := got[0]
	if s.TraceID != "tr-x" || s.CollectionStatus != "partial" || s.PVC != "pvc-a" {
		t.Fatalf("snapshot = %+v", s)
	}
	if s.Metrics.IOWaitMS == nil || s.Metrics.IOWaitMS.Reason == "" {
		t.Fatalf("agent-less iowait must carry reason: %+v", s.Metrics.IOWaitMS)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].FileCountBySizeBucket.Buckets["lt_4k"] != 1 {
		t.Fatalf("volume scan = %+v", s.Volumes)
	}
}

// 짧은 단계의 워크로드 컨테이너를 노드 에이전트가 보도록, 사이드카는 스캔 주기마다 에이전트를 조회한다.
func TestSidecarRefreshesAgentEveryScan(t *testing.T) {
	var hits int32
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_ = json.NewEncoder(w).Encode(AgentCounters{Node: "n"})
	}))
	defer agent.Close()
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusCreated) }))
	defer orch.Close()
	cfg := SidecarConfig{
		Identity: Identity{TraceID: "tr", PodUID: "u", Volumes: []VolumeSpec{{PVC: "p", MountPath: t.TempDir()}}},
		ProcRoot: t.TempDir(), AgentURL: agent.URL, OrchURL: orch.URL, Window: time.Hour, ScanEvery: 20 * time.Millisecond,
		HTTP: &http.Client{Timeout: time.Second},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { cfg.Run(ctx); close(done) }()
	time.Sleep(230 * time.Millisecond)
	cancel()
	<-done
	// 시작 1 + 종료 1 + 스캔 주기(약 10회) — 시작·종료만이면 2
	if n := atomic.LoadInt32(&hits); n < 6 {
		t.Fatalf("agent refreshed %d times; want refresh on every scan tick", n)
	}
}

// WINDOW가 0 이하이면 time.NewTicker가 panic → 네이티브 사이드카 CrashLoop. 수집하지 않고 사유를 남기며 종료 신호만 기다린다(리뷰 #18).
func TestSidecarRunInvalidWindowDoesNotPanic(t *testing.T) {
	cfg := SidecarConfig{Identity: Identity{TraceID: "tr"}, ProcRoot: t.TempDir(), Window: 0, HTTP: &http.Client{Timeout: time.Second}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cfg.Run(ctx)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
