package ioobserve

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 짧게 끝나는 단계(예: 18초 produce)의 컨테이너는 사이드카가 시작·종료 시점에만 물으면 보이지 않는다.
// 에이전트는 파드별로 본 적 있는 워크로드 cgroup·볼륨 마운트 ID를 누적해, 종료된 컨테이너의 바이트도 센다.
func TestPodSeenAccumulatesAcrossCalls(t *testing.T) {
	s := newPodSeen()
	t0 := time.Unix(100, 0)
	s.observe([]uint64{11}, map[string][]uint64{"/data": {501}}, t0)                // 워크로드 실행 중
	s.observe([]uint64{12}, map[string][]uint64{"/data": {777}, "/other": nil}, t0) // 다른 컨테이너
	s.observe(nil, map[string][]uint64{}, t0.Add(time.Minute))                      // 워크로드 종료 후
	if got := s.cgroupIDs(); !reflect.DeepEqual(got, []uint64{11, 12}) {
		t.Fatalf("cgroups = %v", got)
	}
	if got := s.mountIDs("/data"); !reflect.DeepEqual(got, []uint64{501, 777}) {
		t.Fatalf("mounts = %v", got)
	}
	if s.mountIDs("/none") != nil || !s.last.Equal(t0.Add(time.Minute)) {
		t.Fatalf("unknown path / last = %v %v", s.mountIDs("/none"), s.last)
	}
}

func TestSumByMounts(t *testing.T) {
	bc := CgroupCounters{ReadBytesByMount: map[uint64]uint64{501: 10, 777: 5, 999: 100}, WriteBytesByMount: map[uint64]uint64{501: 3}}
	r, w := sumByMounts(bc, []uint64{501, 777})
	if r != 15 || w != 3 {
		t.Fatalf("r=%v w=%v (sidecar's own mount 999 must not count)", r, w)
	}
}

func TestIsInfraComm(t *testing.T) {
	for comm, want := range map[string]bool{"pause": true, "io-observer": true, "python3": false, "argoexec": false} {
		if isInfraComm(comm) != want {
			t.Fatalf("%q", comm)
		}
	}
}

// 파드 cgroup 중 워크로드 컨테이너만(pause·io-observer 제외) 고르고, 그 프로세스들의 볼륨 마운트 ID를 모은다.
func TestWorkloadView(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	mk := func(pid int, comm, mountinfo string) {
		d := filepath.Join(proc, strconv.Itoa(pid))
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "mountinfo"), []byte(mountinfo), 0o644)
	}
	mi := func(id int, mp string) string {
		return strconv.Itoa(id) + " 1 0:50 /sub " + mp + " rw - nfs4 10.0.4.80:/export rw\n"
	}
	mk(10, "pause", "")
	mk(20, "io-observer", mi(900, "/data"))
	mk(30, "python3", mi(501, "/data"))
	mk(31, "python3", mi(501, "/data"))
	mkc := func(name string, pids ...int) string {
		d := filepath.Join(root, "cg", name)
		os.MkdirAll(d, 0o755)
		var b strings.Builder
		for _, p := range pids {
			b.WriteString(strconv.Itoa(p) + "\n")
		}
		os.WriteFile(filepath.Join(d, "cgroup.procs"), []byte(b.String()), 0o644)
		return d
	}
	pc := PodCgroup{Containers: []string{mkc("pause", 10), mkc("sidecar", 20), mkc("main", 30, 31), mkc("exited")}}
	pc.IDs = make([]uint64, 0)
	for _, c := range pc.Containers {
		id, _ := inodeOf(c)
		pc.IDs = append(pc.IDs, id)
	}
	cgs, mounts := workloadView(proc, pc, []string{"/data", "/missing"})
	mainID, _ := inodeOf(pc.Containers[2])
	if len(cgs) != 1 || cgs[0] != mainID {
		t.Fatalf("workload cgroups = %v want [%d]", cgs, mainID)
	}
	if !reflect.DeepEqual(mounts["/data"], []uint64{501}) || len(mounts["/missing"]) != 0 {
		t.Fatalf("mounts = %v", mounts)
	}
}

// fanotify·net/dev 기준 프로세스는 워크로드여야 한다 — 사이드카는 같은 경로에 같은 PVC를 마운트하므로 제외(리뷰 #1).
func TestPickWorkloadRefSkipsSidecar(t *testing.T) {
	root := t.TempDir()
	mk := func(pid int, comm, mountinfo string) {
		d := filepath.Join(root, strconv.Itoa(pid))
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "comm"), []byte(comm+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "mountinfo"), []byte(mountinfo), 0o644)
	}
	mk(10, "python3", "501 1 0:50 /x /data rw - nfs4 s:/e rw\n")
	mk(20, "io-observer", "900 1 0:50 /x /data rw - nfs4 s:/e rw\n") // 사이드카(목록 마지막)
	mk(30, "pause", "")
	_, ref := pickWorkloadRef(root, []int{10, 30, 20}, []string{"/data"})
	if ref != 10 {
		t.Fatalf("ref pid = %d, want workload 10 (not sidecar 20)", ref)
	}
}
