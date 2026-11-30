//go:build linux

package ioobserve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// AgentConfig는 노드 에이전트 설정이다. 경로는 호스트 마운트 위치(DaemonSet hostPath)다.
type AgentConfig struct {
	Node        string
	ProcRoot    string // 호스트 /proc (hostPID)
	CgroupRoot  string // 호스트 /sys/fs/cgroup
	SysBlock    string // /sys/block
	TracefsRoot string // /sys/kernel/tracing 또는 /sys/kernel/debug/tracing
	BTFPath     string // /sys/kernel/btf/vmlinux
	Bpftrace    string // bpftrace 실행 파일
	HostRoot    string // NFS 서버가 로컬일 때 export 경로 stat용(호스트 / 마운트 위치)
	Interval    int
	MaxRecent   int
	WatcherIdle time.Duration
}

// Agent는 파드별 커널 카운터를 HTTP로 제공한다.
type Agent struct {
	cfg         AgentConfig
	acc         *Accumulator
	bpfReason   string
	kfuncReason string
	mu          sync.Mutex
	watchers    map[string]*watchEntry // podUID|mountPath
	seen        map[string]*podSeen    // podUID → 본 적 있는 워크로드 cgroup·볼륨 마운트 ID(종료된 컨테이너 포함)
	localIPs    map[string]bool
	localIPsReason string // 호스트 주소를 못 읽은 사유(비면 정상)
}

type watchEntry struct {
	w        *MountWatcher
	pid      int
	lastUsed time.Time
	err      string
}

// NewAgent는 커널 기능을 점검하고 가능한 범위에서 bpftrace를 기동한다.
func NewAgent(ctx context.Context, cfg AgentConfig) *Agent {
	a := &Agent{cfg: cfg, acc: NewAccumulator(), watchers: map[string]*watchEntry{}, seen: map[string]*podSeen{}}
	a.localIPs, a.localIPsReason = hostLocalAddrs(cfg.ProcRoot)
	tps, tpReason := listSyscallTracepoints(cfg.TracefsRoot)
	_, btfErr := os.Stat(cfg.BTFPath)
	switch {
	case tpReason != "":
		a.bpfReason = tpReason
	case cfg.Bpftrace == "":
		a.bpfReason = "bpftrace 실행 파일 미지정으로 eBPF 추적 불가"
	default:
		if _, err := exec.LookPath(cfg.Bpftrace); err != nil {
			a.bpfReason = "bpftrace 미설치로 eBPF 추적 불가"
		}
	}
	kfunc := btfErr == nil
	if !kfunc {
		a.kfuncReason = "커널 BTF(/sys/kernel/btf/vmlinux) 부재로 kfunc 기반 볼륨별 바이트·오프셋 추적 불가"
	}
	if a.bpfReason == "" {
		go a.runBpftrace(ctx, ProgramOptions{Tracepoints: tps, KFunc: kfunc, IntervalSeconds: cfg.Interval})
	}
	go a.gcLoop(ctx)
	go a.discoverLoop(ctx)
	return a
}

// discoverLoop는 등록된 파드(사이드카가 조회한 적 있는)의 워크로드 cgroup·마운트를 BPF 주기로 탐색한다.
// 사이드카 스캔 주기보다 짧게 끝나는 단계 컨테이너도 bpftrace 누적값으로 셀 수 있게 하기 위함이다.
func (a *Agent) discoverLoop(ctx context.Context) {
	iv := time.Duration(a.cfg.Interval) * time.Second
	if iv <= 0 {
		iv = 2 * time.Second
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.discoverOnce()
		}
	}
}

func (a *Agent) discoverOnce() {
	a.mu.Lock()
	targets := map[string][]string{}
	for uid, ps := range a.seen {
		targets[uid] = append([]string(nil), ps.paths...)
	}
	a.mu.Unlock()
	for uid, paths := range targets {
		pc, err := FindPodCgroup(a.cfg.CgroupRoot, uid)
		if err != nil {
			continue // 파드 종료 — 기존 기록은 GC까지 유지(최종 구간 합산용)
		}
		cgs, mounts := workloadView(a.cfg.ProcRoot, pc, paths)
		a.mu.Lock()
		if ps := a.seen[uid]; ps != nil {
			ps.merge(cgs, mounts)
		}
		a.mu.Unlock()
	}
}

func listSyscallTracepoints(root string) (map[string]bool, string) {
	ents, err := os.ReadDir(filepath.Join(root, "events", "syscalls"))
	if err != nil {
		return nil, "tracefs 미가용으로 syscall 카운트 불가"
	}
	tp := map[string]bool{}
	for _, e := range ents {
		tp[e.Name()] = true
	}
	return tp, ""
}

func (a *Agent) setBPFReason(r string) {
	a.mu.Lock()
	a.bpfReason = r
	a.mu.Unlock()
}

func (a *Agent) runBpftrace(ctx context.Context, opts ProgramOptions) {
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, a.cfg.Bpftrace, "-f", "json", "-e", BuildProgram(opts))
		out, err := cmd.StdoutPipe()
		if err != nil {
			a.setBPFReason("bpftrace 기동 실패: " + err.Error())
			return
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			a.setBPFReason("bpftrace 기동 실패(권한 CAP_BPF/CAP_PERFMON 필요): " + err.Error())
			return
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			if err := a.acc.Feed(sc.Text()); err != nil {
				log.Printf("[io-observer] bpftrace line ignored: %v", err)
			}
		}
		err = cmd.Wait()
		if ctx.Err() != nil {
			return
		}
		msg := strings.TrimSpace(stderr.String())
		if opts.KFunc && BpftraceKFuncUnsupported(msg) {
			// BTF는 있으나 커널이 kfunc trampoline 미지원: 볼륨별 바이트만 unavailable, syscall 카운트는 tracepoint로 계속.
			a.mu.Lock()
			a.kfuncReason = "커널 kfunc/kretfunc(BPF trampoline) 미지원으로 볼륨별 바이트·오프셋 추적 불가(syscall 카운트는 tracepoint로 수집)"
			a.mu.Unlock()
			opts.KFunc = false
			log.Printf("[io-observer] kfunc unsupported by kernel — restarting bpftrace with tracepoints only")
			continue
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		a.setBPFReason(fmt.Sprintf("bpftrace 비정상 종료(%v): %s", err, msg))
		log.Printf("[io-observer] bpftrace exited: %v %s — restart in 10s", err, msg)
		time.Sleep(10 * time.Second)
		a.setBPFReason("")
	}
}

func (a *Agent) gcLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		var closing []*MountWatcher
		for k, e := range a.watchers {
			alive := e.pid > 0 && pidAlive(a.cfg.ProcRoot, e.pid)
			if !alive || time.Since(e.lastUsed) > a.cfg.WatcherIdle {
				if e.w != nil {
					closing = append(closing, e.w)
				}
				delete(a.watchers, k)
			}
		}
		for uid, ps := range a.seen {
			if time.Since(ps.last) > a.cfg.WatcherIdle {
				delete(a.seen, uid)
			}
		}
		tracked := map[uint64]bool{}
		for _, ps := range a.seen {
			for id := range ps.cgroups {
				tracked[id] = true
			}
		}
		a.mu.Unlock()
		// Close는 poll 루프 종료를 기다리므로 잠금 밖에서 한다(요청 처리 지연 방지).
		for _, w := range closing {
			w.Close()
		}
		// 등록 파드가 관측하지 않는 오래된 cgroup 누적값 정리(메모리 무한 증가 방지).
		a.acc.Prune(a.cfg.WatcherIdle, func(id uint64) bool { return tracked[id] })
	}
}

func pidAlive(procRoot string, pid int) bool {
	_, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid)))
	return err == nil
}


// Counters는 파드 하나의 현재 누적 카운터를 수집한다. mounts는 컨테이너 내부 볼륨 마운트 경로다.
func (a *Agent) Counters(podUID string, mounts []string) AgentCounters {
	out := AgentCounters{Node: a.cfg.Node, At: time.Now(), PodUID: podUID}
	pc, err := FindPodCgroup(a.cfg.CgroupRoot, podUID)
	if err != nil {
		out.CgroupReason = "파드 cgroup을 찾지 못함(cgroup v1이거나 파드 종료): " + err.Error()
		out.ProcReason, out.NetReason, out.BPFReason = out.CgroupReason, out.CgroupReason, out.CgroupReason
		out.Devices = a.devices()
		return out
	}
	if b, err := os.ReadFile(filepath.Join(pc.Dir, "io.stat")); err == nil {
		s := ParseCgroupIOStat(string(b))
		out.IOStat = &s
	} else {
		out.CgroupReason = "cgroup v2 io 컨트롤러 미활성으로 io.stat 없음"
	}
	if b, err := os.ReadFile(filepath.Join(pc.Dir, "io.pressure")); err == nil {
		if v, ok := ParsePressureSomeTotalUS(string(b)); ok {
			out.PressureSomeUS = &v
		}
	}
	pids := pc.PIDs()
	var sum ProcIO
	n := 0
	for _, pid := range pids {
		if b, err := os.ReadFile(filepath.Join(a.cfg.ProcRoot, strconv.Itoa(pid), "io")); err == nil {
			if p, err := ParseProcIO(string(b)); err == nil {
				sum = sum.Add(p)
				n++
			}
		}
	}
	if n > 0 {
		out.ProcIO = &sum
	} else {
		out.ProcReason = "파드 프로세스의 /proc/<pid>/io를 읽지 못함"
	}
	// 워크로드 프로세스(볼륨을 모두 마운트한 마지막 워크로드 pid, 사이드카·pause 제외)를 기준으로 netns·mountinfo를 읽는다.
	mi, ref := pickWorkloadRef(a.cfg.ProcRoot, pids, mounts)
	if ref > 0 {
		if b, err := os.ReadFile(filepath.Join(a.cfg.ProcRoot, strconv.Itoa(ref), "net", "dev")); err == nil {
			if nd, err := ParseNetDev(string(b)); err == nil {
				out.Net = &nd
			}
		}
	}
	if out.Net == nil {
		out.NetReason = "파드 네트워크 네임스페이스 net/dev를 읽지 못함"
	}
	// 워크로드 컨테이너(pause·io-observer 제외)의 cgroup과 볼륨 마운트 ID를 누적한다 — 조회 사이에 끝난 컨테이너도
	// bpftrace 누적값으로 세고, 사이드카 자기 스캔(다른 cgroup·마운트 ID)은 제외한다.
	wcg, wmounts := workloadView(a.cfg.ProcRoot, pc, mounts)
	a.mu.Lock()
	bpfReason, kfuncReason := a.bpfReason, a.kfuncReason
	ps := a.seen[podUID]
	if ps == nil {
		ps = newPodSeen()
		a.seen[podUID] = ps
	}
	ps.paths = append([]string(nil), mounts...)
	ps.observe(wcg, wmounts, time.Now())
	cgIDs := ps.cgroupIDs()
	mountIDs := map[string][]uint64{}
	for _, mp := range mounts {
		mountIDs[mp] = ps.mountIDs(mp)
	}
	a.mu.Unlock()
	var bc CgroupCounters
	if bpfReason == "" {
		bc = a.acc.Cgroups(cgIDs)
		out.BPF = &bc
	} else {
		out.BPFReason = bpfReason
	}
	out.KFuncReason = kfuncReason
	for _, mp := range mounts {
		out.Mounts = append(out.Mounts, a.mountCounters(podUID, ref, mi, mp, mountIDs[mp], bc, bpfReason, kfuncReason))
	}
	out.Devices = a.devices()
	return out
}


func (a *Agent) mountCounters(podUID string, pid int, mi []Mount, path string, workloadMounts []uint64, bc CgroupCounters, bpfReason, kfuncReason string) MountCounters {
	mc := MountCounters{Path: path}
	m, ok := MountByPath(mi, path)
	if !ok {
		mc.BytesReason = "컨테이너 mountinfo에 볼륨 마운트 없음"
		mc.EventReason = mc.BytesReason
		mc.DeviceReason = mc.BytesReason
		return mc
	}
	mc.MountID, mc.FSType, mc.Source = m.ID, m.FSType, m.Source
	switch {
	case bpfReason != "":
		mc.BytesReason = bpfReason
	case kfuncReason != "":
		mc.BytesReason = kfuncReason
	default:
		// 워크로드 컨테이너의 bind mount ID들로만 합산(아직 워크로드가 없으면 0 — 실제로 I/O가 없었음).
		r, w := sumByMounts(bc, workloadMounts)
		mc.ReadBytes, mc.WriteBytes = &r, &w
	}
	// fanotify: 컨테이너의 bind mount를 /proc/<pid>/root/<path>로 지정해 마운트 단위로 mark한다.
	key := podUID + "|" + path
	a.mu.Lock()
	e := a.watchers[key]
	if e == nil {
		e = &watchEntry{pid: pid}
		w, err := WatchMount(filepath.Join(a.cfg.ProcRoot, strconv.Itoa(pid), "root", path), a.cfg.MaxRecent)
		if err != nil {
			e.err = "fanotify mount mark 실패(CAP_SYS_ADMIN 필요): " + err.Error()
		} else {
			e.w = w
		}
		a.watchers[key] = e
	}
	e.lastUsed = time.Now()
	a.mu.Unlock()
	if e.w != nil {
		mc.Events = e.w.Counter.Counts()
		mc.Recent = e.w.Counter.Recent()
	} else {
		mc.EventReason = e.err
	}
	mc.Device, mc.DeviceReason = a.volumeDevice(m)
	return mc
}

// volumeDevice는 볼륨을 담는 로컬 블록 디바이스를 판정한다.
// 로컬 블록 FS는 마운트 소스, NFS는 서버가 이 노드일 때 export 경로의 st_dev로 찾는다.
func (a *Agent) volumeDevice(m Mount) (string, string) {
	if strings.HasPrefix(m.FSType, "nfs") {
		host, path, ok := strings.Cut(m.Source, ":")
		if !ok {
			return "", "NFS 소스 형식을 해석하지 못함"
		}
		if a.localIPsReason != "" {
			return "", a.localIPsReason
		}
		if !a.localIPs[strings.Trim(host, "[]")] {
			return "", ReasonRemoteNFSDevice
		}
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(a.cfg.HostRoot, path), &st); err != nil {
			return "", "NFS export 경로를 호스트에서 stat하지 못함"
		}
		return a.diskOfDev(uint64(st.Dev))
	}
	if strings.HasPrefix(m.Source, "/dev/") {
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(a.cfg.HostRoot, m.Source), &st); err == nil {
			return a.diskOfDev(uint64(st.Rdev))
		}
	}
	return "", "볼륨이 블록 디바이스 기반이 아님(" + m.FSType + ")"
}

// diskOfDev는 dev_t(파티션 포함)를 상위 디스크 이름으로 바꾼다.
func (a *Agent) diskOfDev(dev uint64) (string, string) {
	major, minor := (dev>>8)&0xfff|((dev>>32)&^0xfff), (dev&0xff)|((dev>>12)&^0xff)
	link, err := os.Readlink(filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", major, minor)))
	if err != nil {
		return "", fmt.Sprintf("디바이스 %d:%d를 /sys/dev/block에서 찾지 못함", major, minor)
	}
	parts := strings.Split(link, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if _, err := os.Stat(filepath.Join(a.cfg.SysBlock, parts[i])); err == nil {
			return parts[i], ""
		}
	}
	return "", "파티션의 상위 디스크를 판정하지 못함"
}

func (a *Agent) devices() []BlockDevice {
	ents, err := os.ReadDir(a.cfg.SysBlock)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	bpfReason := a.bpfReason
	a.mu.Unlock()
	var out []BlockDevice
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") || strings.HasPrefix(name, "dm-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.cfg.SysBlock, name, "stat"))
		if err != nil {
			continue
		}
		st, err := ParseBlockStat(string(b))
		if err != nil {
			continue
		}
		bd := BlockDevice{Name: name, Stat: st}
		if r, err := os.ReadFile(filepath.Join(a.cfg.SysBlock, name, "queue", "rotational")); err == nil {
			bd.Rotational = strings.TrimSpace(string(r)) == "1"
		}
		if d, err := os.ReadFile(filepath.Join(a.cfg.SysBlock, name, "dev")); err == nil {
			if mj, mn, ok := strings.Cut(strings.TrimSpace(string(d)), ":"); ok {
				x, _ := strconv.ParseUint(mj, 10, 64)
				y, _ := strconv.ParseUint(mn, 10, 64)
				bd.DevT = x<<20 | y // 커널 내부 dev_t(MKDEV)는 bpftrace args.dev와 같은 인코딩
			}
		}
		if bpfReason != "" {
			bd.HistReason = bpfReason
		} else {
			bd.LatencyUS = a.acc.BlockHist(bd.DevT)
		}
		out = append(out, bd)
	}
	return out
}

// Handler는 GET /v1/pods/<uid>/counters?mounts=/a,/b 와 /healthz를 제공한다.
func (a *Agent) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		r, k := a.bpfReason, a.kfuncReason
		a.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "bpf_reason": r, "kfunc_reason": k})
	})
	mux.HandleFunc("/v1/pods/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/pods/")
		uid, tail, _ := strings.Cut(rest, "/")
		if uid == "" || tail != "counters" {
			http.Error(w, "use /v1/pods/<uid>/counters", http.StatusNotFound)
			return
		}
		var mounts []string
		for _, m := range strings.Split(r.URL.Query().Get("mounts"), ",") {
			if m = strings.TrimSpace(m); m != "" {
				mounts = append(mounts, m)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.Counters(uid, mounts))
	})
	return mux
}
