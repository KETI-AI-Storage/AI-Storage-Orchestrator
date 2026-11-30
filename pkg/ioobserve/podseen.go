package ioobserve

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// podSeen은 노드 에이전트가 파드별로 지금까지 본 워크로드 cgroup ID와 볼륨 경로별 마운트 ID다.
// 사이드카가 주기적으로 조회할 때마다 누적되므로, 조회 사이에 끝난 컨테이너의 바이트도 bpftrace 누적값에서 셀 수 있다.
// 볼륨 바이트는 워크로드 컨테이너의 bind mount ID로만 합산한다(사이드카 자기 스캔 읽기는 다른 마운트 ID라 제외).
type podSeen struct {
	cgroups map[uint64]bool
	mounts  map[string]map[uint64]bool
	paths   []string  // 사이드카가 요청한 볼륨 마운트 경로(에이전트 주기 탐색용)
	last    time.Time // 마지막 사이드카 조회 시각(GC 기준 — 에이전트 자체 탐색은 갱신하지 않음)
}

func newPodSeen() *podSeen {
	return &podSeen{cgroups: map[uint64]bool{}, mounts: map[string]map[uint64]bool{}}
}

func (s *podSeen) observe(cgroupIDs []uint64, mountsByPath map[string][]uint64, now time.Time) {
	s.merge(cgroupIDs, mountsByPath)
	s.last = now
}

// merge는 조회 시각을 바꾸지 않고 관측만 누적한다(에이전트 주기 탐색).
func (s *podSeen) merge(cgroupIDs []uint64, mountsByPath map[string][]uint64) {
	for _, id := range cgroupIDs {
		s.cgroups[id] = true
	}
	for path, ids := range mountsByPath {
		if len(ids) == 0 {
			continue
		}
		if s.mounts[path] == nil {
			s.mounts[path] = map[uint64]bool{}
		}
		for _, id := range ids {
			s.mounts[path][id] = true
		}
	}
}

func sortedKeys(m map[uint64]bool) []uint64 {
	if len(m) == 0 {
		return nil
	}
	out := make([]uint64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s *podSeen) cgroupIDs() []uint64           { return sortedKeys(s.cgroups) }
func (s *podSeen) mountIDs(path string) []uint64 { return sortedKeys(s.mounts[path]) }

// sumByMounts는 주어진 마운트 ID들의 누적 읽기·쓰기 바이트 합이다.
func sumByMounts(bc CgroupCounters, ids []uint64) (uint64, uint64) {
	var r, w uint64
	for _, id := range ids {
		r += bc.ReadBytesByMount[id]
		w += bc.WriteBytesByMount[id]
	}
	return r, w
}

// isInfraComm은 워크로드가 아닌 파드 내부 프로세스(sandbox pause, 관측 사이드카)인지다.
func isInfraComm(comm string) bool {
	return comm == "pause" || comm == "io-observer"
}

// workloadView는 파드 컨테이너 cgroup 중 워크로드 프로세스(isInfraComm 아님)가 있는 것의 cgroup ID와,
// 그 워크로드 프로세스들의 mountinfo에서 찾은 볼륨 경로별 마운트 ID를 돌려준다.
func workloadView(procRoot string, pc PodCgroup, paths []string) ([]uint64, map[string][]uint64) {
	var cgs []uint64
	mounts := map[string][]uint64{}
	seenMount := map[string]map[uint64]bool{}
	for _, dir := range pc.Containers {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			continue
		}
		workload := false
		for _, f := range strings.Fields(string(b)) {
			comm, err := os.ReadFile(filepath.Join(procRoot, f, "comm"))
			if err != nil || isInfraComm(strings.TrimSpace(string(comm))) {
				continue
			}
			workload = true
			mi, err := os.ReadFile(filepath.Join(procRoot, f, "mountinfo"))
			if err != nil {
				continue
			}
			ms := ParseMountInfo(string(mi))
			for _, p := range paths {
				if m, ok := MountByPath(ms, p); ok {
					if seenMount[p] == nil {
						seenMount[p] = map[uint64]bool{}
					}
					if !seenMount[p][m.ID] {
						seenMount[p][m.ID] = true
						mounts[p] = append(mounts[p], m.ID)
					}
				}
			}
		}
		if workload {
			if id, ok := inodeOf(dir); ok {
				cgs = append(cgs, id)
			}
		}
	}
	return cgs, mounts
}

// pickWorkloadRef는 볼륨 마운트를 모두 가진 워크로드 프로세스(pause·io-observer 제외)를 기준으로 고른다.
// 모두 가진 프로세스가 없으면 워크로드 중 마지막 것을 쓴다. 기준은 fanotify mark·net/dev·mountinfo 조회에 쓰인다.
func pickWorkloadRef(procRoot string, pids []int, mounts []string) ([]Mount, int) {
	var mi []Mount
	ref := 0
	for i := len(pids) - 1; i >= 0; i-- {
		p := strconv.Itoa(pids[i])
		if comm, err := os.ReadFile(filepath.Join(procRoot, p, "comm")); err != nil || isInfraComm(strings.TrimSpace(string(comm))) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, p, "mountinfo"))
		if err != nil {
			continue
		}
		cand := ParseMountInfo(string(b))
		all := true
		for _, m := range mounts {
			if _, ok := MountByPath(cand, m); !ok {
				all = false
				break
			}
		}
		if all || ref == 0 {
			mi, ref = cand, pids[i]
			if all {
				break
			}
		}
	}
	return mi, ref
}
