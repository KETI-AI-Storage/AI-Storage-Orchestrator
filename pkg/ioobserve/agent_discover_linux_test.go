//go:build linux

package ioobserve

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// 노드 에이전트는 등록된(사이드카가 한 번이라도 조회한) 파드의 워크로드 cgroup·마운트를 사이드카 조회와 무관하게
// 주기적으로 본다 — 스캔 주기(15s)보다 짧게 끝나는 단계(4.80 produce 12.9s)도 놓치지 않기 위함.
func TestAgentDiscoverOnceTracksRegisteredPods(t *testing.T) {
	root := t.TempDir()
	cg := filepath.Join(root, "cgroup")
	proc := filepath.Join(root, "proc")
	podDir := filepath.Join(cg, "kubepods.slice", "kubepods-podabc_1.slice")
	main := filepath.Join(podDir, "cri-containerd-main.scope")
	_ = os.MkdirAll(main, 0o755)
	_ = os.WriteFile(filepath.Join(main, "cgroup.procs"), []byte("42\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(proc, "42"), 0o755)
	_ = os.WriteFile(filepath.Join(proc, "42", "comm"), []byte("python3\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proc, "42", "mountinfo"), []byte("777 1 0:50 /x /data rw - nfs4 10.0.4.80:/e rw\n"), 0o644)

	a := &Agent{cfg: AgentConfig{ProcRoot: proc, CgroupRoot: cg}, seen: map[string]*podSeen{}}
	ps := newPodSeen()
	ps.paths = []string{"/data"}
	a.seen["abc-1"] = ps
	a.discoverOnce()
	mainID, _ := inodeOf(main)
	if got := a.seen["abc-1"].cgroupIDs(); !reflect.DeepEqual(got, []uint64{mainID}) {
		t.Fatalf("cgroups = %v want [%d]", got, mainID)
	}
	if got := a.seen["abc-1"].mountIDs("/data"); !reflect.DeepEqual(got, []uint64{777}) {
		t.Fatalf("mounts = %v", got)
	}
	// 파드가 사라져도 기존 기록은 유지(종료 후 최종 구간에서 합산)하고 오류로 지우지 않는다
	_ = os.RemoveAll(podDir)
	a.discoverOnce()
	if len(a.seen["abc-1"].cgroupIDs()) != 1 {
		t.Fatal("seen state must survive pod cgroup removal until GC")
	}
}
