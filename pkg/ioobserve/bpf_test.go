package ioobserve

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestBuildProgramOnlyUsesAvailableTracepoints(t *testing.T) {
	avail := map[string]bool{"sys_enter_fsync": true, "sys_exit_fsync": true, "sys_enter_getdents64": true, "sys_enter_statx": true, "sys_enter_newfstatat": true}
	p := BuildProgram(ProgramOptions{Tracepoints: avail, IntervalSeconds: 5, KFunc: true})
	for _, want := range []string{"sys_enter_fsync", "sys_enter_getdents64", "sys_enter_statx", "sys_enter_newfstatat", "kretfunc:vmlinux:vfs_read", "offsetof(struct mount, mnt)", "interval:s:5", "block_rq_complete"} {
		if !strings.Contains(p, want) {
			t.Fatalf("program missing %q:\n%s", want, p)
		}
	}
	for _, absent := range []string{"sys_enter_newlstat", "sys_enter_fdatasync"} {
		if strings.Contains(p, absent) {
			t.Fatalf("program must not reference unavailable %q", absent)
		}
	}
	noKfunc := BuildProgram(ProgramOptions{Tracepoints: avail, IntervalSeconds: 5})
	if strings.Contains(noKfunc, "kfunc") || strings.Contains(noKfunc, "kretfunc") {
		t.Fatal("kfunc probes must be omitted when BTF/kfunc unavailable")
	}
}

func TestAccumulatorCumulativeAcrossIntervals(t *testing.T) {
	acc := NewAccumulator()
	lines := []string{
		`{"type": "attached_probes", "data": {"probes": 9}}`,
		`{"type": "map", "data": {"@readdir": {"100": 3, "200": 9}}}`,
		`{"type": "map", "data": {"@getattr": {"100": 10}}}`,
		`{"type": "map", "data": {"@fsync_ns": {"100": 4000000}}}`,
		`{"type": "map", "data": {"@fsync_cnt": {"100": 2}}}`,
		`{"type": "map", "data": {"@rbytes": {"100,33": 4096, "100,40": 100}}}`,
		`{"type": "map", "data": {"@wbytes": {"100,33": 50}}}`,
		`{"type": "map", "data": {"@rd_seq": {"100": 6}}}`,
		`{"type": "map", "data": {"@rd_rand": {"100": 2}}}`,
		`{"type": "hist", "data": {"@blk_us": {"8388608": [{"min": 0, "max": 99, "count": 90}, {"min": 100, "max": 199, "count": 5}, {"min": 200, "max": 299, "count": 5}]}}}`,
		`{"type": "map", "data": {"@readdir": {"100": 2}}}`,
	}
	for _, l := range lines {
		if err := acc.Feed(l); err != nil {
			t.Fatalf("feed %s: %v", l, err)
		}
	}
	c := acc.Cgroups([]uint64{100})
	if c.Readdir != 5 || c.Getattr != 10 || c.FsyncNS != 4000000 || c.FsyncCount != 2 || c.ReadSeq != 6 || c.ReadRand != 2 {
		t.Fatalf("cgroup counters = %+v", c)
	}
	if c.ReadBytesByMount[33] != 4096 || c.ReadBytesByMount[40] != 100 || c.WriteBytesByMount[33] != 50 {
		t.Fatalf("per-mount = %+v", c)
	}
	h := acc.BlockHist(8388608)
	if p95, ok := h.Percentile(0.95); !ok || p95 != 199 {
		t.Fatalf("p95 = %v %v", p95, ok)
	}
	if err := acc.Feed(`{"type":"map","data":{"@x":{"bad":1}}}`); err != nil {
		t.Fatal("unknown maps must be ignored, not error")
	}
}

func TestCounterDeltasAndRatios(t *testing.T) {
	a := CgroupCounters{Readdir: 1, Getattr: 2, FsyncNS: 1000000, FsyncCount: 1, ReadSeq: 1, ReadRand: 1, ReadBytesByMount: map[uint64]uint64{33: 10}, WriteBytesByMount: map[uint64]uint64{}}
	b := CgroupCounters{Readdir: 4, Getattr: 12, FsyncNS: 7000000, FsyncCount: 3, ReadSeq: 7, ReadRand: 3, ReadBytesByMount: map[uint64]uint64{33: 110}, WriteBytesByMount: map[uint64]uint64{33: 5}}
	d := b.Sub(a)
	if d.Readdir != 3 || d.Getattr != 10 || d.ReadBytesByMount[33] != 100 || d.WriteBytesByMount[33] != 5 {
		t.Fatalf("delta = %+v", d)
	}
	if v, ok := d.FsyncAvgMS(); !ok || math.Abs(v-3.0) > 1e-9 {
		t.Fatalf("fsync avg = %v %v", v, ok)
	}
	if v, ok := d.RandomReadRatio(); !ok || math.Abs(v-0.25) > 1e-9 {
		t.Fatalf("random = %v %v", v, ok)
	}
	if _, ok := (CgroupCounters{}).FsyncAvgMS(); ok {
		t.Fatal("no fsync -> unavailable")
	}
}

func TestHistDelta(t *testing.T) {
	a := Hist{Buckets: []HistBucket{{Min: 0, Max: 99, Count: 10}}}
	b := Hist{Buckets: []HistBucket{{Min: 0, Max: 99, Count: 12}, {Min: 100, Max: 199, Count: 8}}}
	d := b.Sub(a)
	if v, ok := d.Percentile(0.5); !ok || v != 199 {
		t.Fatalf("p50 of delta = %v %v (%+v)", v, ok, d)
	}
	if _, ok := (Hist{}).Percentile(0.95); ok {
		t.Fatal("empty hist must be unavailable")
	}
}

func TestBpftraceKFuncUnsupported(t *testing.T) {
	stderr := "stdin:6-7: ERROR: kfunc/kretfunc not available for your kernel version.\nstdin:7-8: ERROR: kfunc/kretfunc not available for your kernel version."
	if !BpftraceKFuncUnsupported(stderr) {
		t.Fatal("kfunc unsupported stderr must be detected")
	}
	for _, s := range []string{"", "ERROR: Could not resolve symbol: /proc/self/exe:BEGIN_trigger", "Lost 3 events"} {
		if BpftraceKFuncUnsupported(s) {
			t.Fatalf("false positive for %q", s)
		}
	}
	// tracepoint 전용 프로그램은 kfunc 프로브를 포함하지 않는다
	if p := BuildProgram(ProgramOptions{Tracepoints: map[string]bool{"sys_enter_read": true, "sys_exit_read": true}, KFunc: false, IntervalSeconds: 2}); strings.Contains(p, "kfunc:") {
		t.Fatalf("tracepoint-only program has kfunc probes:\n%s", p)
	}
}

// bpftrace는 정의되지 않은 맵을 clear()하면 프로그램 전체를 거부한다(커널 5.4 tracepoint 전용 모드에서 실측).
func TestBuildProgramClearsOnlyDefinedMaps(t *testing.T) {
	re := regexp.MustCompile(`clear\((@[a-z_]+)\)`)
	for _, o := range []ProgramOptions{
		{Tracepoints: map[string]bool{}, KFunc: false, IntervalSeconds: 2},
		{Tracepoints: map[string]bool{"sys_enter_read": true, "sys_exit_read": true}, KFunc: false, IntervalSeconds: 2},
		{Tracepoints: map[string]bool{"sys_enter_fsync": true, "sys_exit_fsync": true}, KFunc: true, IntervalSeconds: 2},
	} {
		p := BuildProgram(o)
		for _, m := range re.FindAllStringSubmatch(p, -1) {
			if !strings.Contains(p, m[1]+"[") {
				t.Fatalf("opts %+v: %s cleared but never defined:\n%s", o, m[1], p)
			}
		}
	}
}

// 순차/랜덤 판정은 일반 파일 읽기만 센다 — 소켓·파이프·procfs 읽기는 위치가 0이라 모두 랜덤으로 오분류된다(리뷰 #8).
func TestBuildProgramSeqRandOnlyRegularFiles(t *testing.T) {
	p := BuildProgram(ProgramOptions{Tracepoints: map[string]bool{}, KFunc: true, IntervalSeconds: 2})
	i := strings.Index(p, "@rd_seq")
	if i < 0 || !strings.Contains(p[:i], "i_mode & 0xf000) == 0x8000") {
		t.Fatalf("seq/rand counting must be gated on S_IFREG:\n%s", p)
	}
}

// 누적기는 노드의 모든 cgroup을 키로 쌓으므로, 오래 갱신 없고 관측 대상(등록 파드)도 아닌 cgroup은 정리한다(리뷰 #10).
func TestAccumulatorPrunesIdleUntrackedCgroups(t *testing.T) {
	a := NewAccumulator()
	t0 := time.Unix(1000, 0)
	a.now = func() time.Time { return t0 }
	_ = a.Feed(`{"type":"map","data":{"@readdir":{"11":5,"22":7}}}`)
	_ = a.Feed(`{"type":"map","data":{"@rbytes":{"11,501":100,"22,601":200}}}`)
	a.now = func() time.Time { return t0.Add(10 * time.Minute) }
	_ = a.Feed(`{"type":"map","data":{"@readdir":{"33":1}}}`)             // 최근 갱신
	n := a.Prune(5*time.Minute, func(id uint64) bool { return id == 22 }) // 22는 등록 파드가 관측 중
	if n != 1 {
		t.Fatalf("pruned %d cgroups, want 1 (only idle+untracked 11)", n)
	}
	if c := a.Cgroups([]uint64{11}); c.Readdir != 0 || c.ReadBytesByMount[501] != 0 {
		t.Fatalf("cgroup 11 must be pruned: %+v", c)
	}
	if c := a.Cgroups([]uint64{22, 33}); c.Readdir != 8 || c.ReadBytesByMount[601] != 200 {
		t.Fatalf("tracked/recent cgroups kept: %+v", c)
	}
}

// p95가 lhist 상한 초과(overflow) 버킷이면 값은 하한일 뿐이다 — measured가 아니라 하한 표시(리뷰 #20).
func TestPercentileReportsOverflowAsLowerBound(t *testing.T) {
	h := Hist{Buckets: []HistBucket{{Min: 0, Max: 100, Count: 1}, {Min: 100000, Max: -1, Count: 99}}}
	v, lower, ok := h.PercentileBound(0.95)
	if !ok || !lower || v != 100000 {
		t.Fatalf("v=%v lower=%v ok=%v", v, lower, ok)
	}
	h = Hist{Buckets: []HistBucket{{Min: 0, Max: 100, Count: 99}, {Min: 100000, Max: -1, Count: 1}}}
	if v, lower, ok = h.PercentileBound(0.95); !ok || lower || v != 100 {
		t.Fatalf("in-range p95 v=%v lower=%v", v, lower)
	}
}
