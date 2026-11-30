package ioobserve

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// PodCgroup은 파드의 cgroup v2 디렉터리와 컨테이너 하위 cgroup이다.
// IDs는 bpftrace `cgroup` builtin과 같은 cgroup id(디렉터리 inode)로, 파드 slice와 컨테이너 scope를 모두 포함한다.
type PodCgroup struct {
	Dir        string
	Containers []string
	IDs        []uint64
}

// FindPodCgroup은 cgroupRoot(/sys/fs/cgroup) 아래에서 파드 UID의 cgroup을 찾는다(systemd·cgroupfs 드라이버 모두).
func FindPodCgroup(cgroupRoot, podUID string) (PodCgroup, error) {
	wants := []string{"pod" + podUID, "pod" + strings.ReplaceAll(podUID, "-", "_")}
	var found string
	for _, top := range []string{"kubepods.slice", "kubepods"} {
		base := filepath.Join(cgroupRoot, top)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() || found != "" {
				return nil
			}
			name := d.Name()
			for _, w := range wants {
				if strings.HasSuffix(strings.TrimSuffix(name, ".slice"), w) {
					found = p
					return fs.SkipAll
				}
			}
			return nil
		})
		if found != "" {
			break
		}
	}
	if found == "" {
		return PodCgroup{}, fmt.Errorf("pod cgroup for %s not found under %s", podUID, cgroupRoot)
	}
	pc := PodCgroup{Dir: found}
	if id, ok := inodeOf(found); ok {
		pc.IDs = append(pc.IDs, id)
	}
	entries, _ := os.ReadDir(found)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(found, e.Name())
		pc.Containers = append(pc.Containers, p)
		if id, ok := inodeOf(p); ok {
			pc.IDs = append(pc.IDs, id)
		}
	}
	return pc, nil
}

func inodeOf(p string) (uint64, bool) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return sys.Ino, true
}

// PIDs는 컨테이너 cgroup.procs의 PID 합집합이다(파드 sandbox(pause) 포함 가능).
func (pc PodCgroup) PIDs() []int {
	seen := map[int]bool{}
	var out []int
	for _, dir := range append([]string{pc.Dir}, pc.Containers...) {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			continue
		}
		for _, f := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(f); err == nil && !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

// Mount는 /proc/<pid>/mountinfo 한 줄이다.
type Mount struct {
	ID         uint64
	Root       string
	MountPoint string
	FSType     string
	Source     string
}

func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ParseMountInfo는 mountinfo 텍스트를 파싱한다.
func ParseMountInfo(text string) []Mount {
	var out []Mount
	for _, line := range strings.Split(text, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f := strings.Fields(pre)
		g := strings.Fields(post)
		if len(f) < 5 || len(g) < 2 {
			continue
		}
		id, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		out = append(out, Mount{ID: id, Root: unescapeOctal(f[3]), MountPoint: unescapeOctal(f[4]), FSType: g[0], Source: unescapeOctal(g[1])})
	}
	return out
}

// MountByPath는 마운트 지점이 정확히 path인 마지막(최상위) 마운트를 찾는다.
func MountByPath(ms []Mount, path string) (Mount, bool) {
	var hit Mount
	ok := false
	for _, m := range ms {
		if m.MountPoint == path {
			hit, ok = m, true
		}
	}
	return hit, ok
}
