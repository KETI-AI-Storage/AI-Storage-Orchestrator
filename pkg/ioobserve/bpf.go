package ioobserve

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProgramOptions는 노드에서 확인된 커널 기능으로 bpftrace 프로그램을 구성하는 입력이다.
type ProgramOptions struct {
	// Tracepoints는 tracefs events/syscalls에 존재하는 이벤트 이름 집합이다.
	Tracepoints map[string]bool
	// KFunc는 BTF 기반 kfunc/kretfunc 사용 가능 여부다(마운트별 바이트·랜덤 읽기).
	KFunc bool
	// IntervalSeconds는 맵 출력·초기화 주기다.
	IntervalSeconds int
}

// getattrSyscalls는 getattr(파일 속성 조회)로 집계하는 stat 계열 syscall이다.
var getattrSyscalls = []string{"statx", "newfstatat", "newstat", "newlstat", "newfstat"}

// BuildProgram은 cgroup(컨테이너) 단위 누적 카운터를 주기적으로 출력하는 bpftrace 프로그램을 만든다.
// 존재하지 않는 tracepoint는 넣지 않는다(attach 실패로 전체가 죽지 않도록).
func BuildProgram(o ProgramOptions) string {
	if o.IntervalSeconds <= 0 {
		o.IntervalSeconds = 10
	}
	has := func(n string) bool { return o.Tracepoints[n] }
	var b strings.Builder
	var printed []string
	for _, sc := range []string{"fsync", "fdatasync"} {
		if has("sys_enter_"+sc) && has("sys_exit_"+sc) {
			fmt.Fprintf(&b, "tracepoint:syscalls:sys_enter_%s { @fs_start[tid] = nsecs; }\n", sc)
			fmt.Fprintf(&b, "tracepoint:syscalls:sys_exit_%s /@fs_start[tid]/ { @fsync_ns[cgroup] = sum(nsecs - @fs_start[tid]); @fsync_cnt[cgroup] = count(); delete(@fs_start[tid]); }\n", sc)
			printed = appendOnce(printed, "@fsync_ns", "@fsync_cnt")
		}
	}
	var rd []string
	for _, sc := range []string{"getdents64", "getdents"} {
		if has("sys_enter_" + sc) {
			rd = append(rd, "tracepoint:syscalls:sys_enter_"+sc)
		}
	}
	if len(rd) > 0 {
		fmt.Fprintf(&b, "%s { @readdir[cgroup] = count(); }\n", strings.Join(rd, ", "))
		printed = appendOnce(printed, "@readdir")
	}
	var ga []string
	for _, sc := range getattrSyscalls {
		if has("sys_enter_" + sc) {
			ga = append(ga, "tracepoint:syscalls:sys_enter_"+sc)
		}
	}
	if len(ga) > 0 {
		fmt.Fprintf(&b, "%s { @getattr[cgroup] = count(); }\n", strings.Join(ga, ", "))
		printed = appendOnce(printed, "@getattr")
	}
	if o.KFunc {
		mnt := "((struct mount *)((uint64)args->file->f_path.mnt - offsetof(struct mount, mnt)))->mnt_id"
		// 읽기 시작 오프셋을 기록해 직전 읽기의 끝과 비교한다(같은 file에서 이어지면 순차, 아니면 랜덤).
		b.WriteString("kfunc:vmlinux:vfs_read { @rd_pos[tid] = *args->pos; }\n")
		fmt.Fprintf(&b, "kretfunc:vmlinux:vfs_read /retval > 0/ { @rbytes[cgroup, %s] = sum(retval); $f = (uint64)args->file; $s = @rd_pos[tid]; if ((args->file->f_inode->i_mode & 0xf000) == 0x8000) { if (@rd_end[$f]) { if (@rd_end[$f] == $s) { @rd_seq[cgroup] = count(); } else { @rd_rand[cgroup] = count(); } } @rd_end[$f] = $s + retval; } delete(@rd_pos[tid]); }\n", mnt)
		fmt.Fprintf(&b, "kretfunc:vmlinux:vfs_write /retval > 0/ { @wbytes[cgroup, %s] = sum(retval); }\n", mnt)
		printed = appendOnce(printed, "@rbytes", "@wbytes", "@rd_seq", "@rd_rand")
	}
	b.WriteString("tracepoint:block:block_rq_issue { @blk_start[args.dev, args.sector] = nsecs; }\n")
	b.WriteString("tracepoint:block:block_rq_complete /@blk_start[args.dev, args.sector]/ { @blk_us[args.dev] = lhist((nsecs - @blk_start[args.dev, args.sector]) / 1000, 0, 100000, 100); delete(@blk_start[args.dev, args.sector]); }\n")
	printed = appendOnce(printed, "@blk_us")
	fmt.Fprintf(&b, "interval:s:%d {", o.IntervalSeconds)
	for _, m := range printed {
		fmt.Fprintf(&b, " print(%s); clear(%s);", m, m)
	}
	if o.KFunc {
		// 파일 포인터 키는 재사용되므로 주기마다 비운다(경계 직후 첫 읽기는 순차/랜덤 판정에서 제외).
		b.WriteString(" clear(@rd_end);")
	}
	b.WriteString(" }\n")
	// END에서는 이 프로그램이 실제로 정의한 임시 맵만 비운다(미정의 맵 clear는 bpftrace가 거부).
	b.WriteString("END {")
	body := b.String()
	for _, m := range []string{"@fs_start", "@blk_start", "@rd_pos", "@rd_end"} {
		if strings.Contains(body, m+"[") {
			fmt.Fprintf(&b, " clear(%s);", m)
		}
	}
	b.WriteString(" }\n")
	return b.String()
}

func appendOnce(list []string, items ...string) []string {
	for _, it := range items {
		found := false
		for _, l := range list {
			if l == it {
				found = true
			}
		}
		if !found {
			list = append(list, it)
		}
	}
	return list
}

// CgroupCounters는 하나 이상의 cgroup(파드의 컨테이너들)에 대한 누적 카운터다.
type CgroupCounters struct {
	Readdir, Getattr    uint64
	FsyncNS, FsyncCount uint64
	ReadSeq, ReadRand   uint64
	ReadBytesByMount    map[uint64]uint64
	WriteBytesByMount   map[uint64]uint64
}

func subU(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// Sub는 c-before delta다.
func (c CgroupCounters) Sub(before CgroupCounters) CgroupCounters {
	d := CgroupCounters{
		Readdir: subU(c.Readdir, before.Readdir), Getattr: subU(c.Getattr, before.Getattr),
		FsyncNS: subU(c.FsyncNS, before.FsyncNS), FsyncCount: subU(c.FsyncCount, before.FsyncCount),
		ReadSeq: subU(c.ReadSeq, before.ReadSeq), ReadRand: subU(c.ReadRand, before.ReadRand),
		ReadBytesByMount: map[uint64]uint64{}, WriteBytesByMount: map[uint64]uint64{},
	}
	for k, v := range c.ReadBytesByMount {
		d.ReadBytesByMount[k] = subU(v, before.ReadBytesByMount[k])
	}
	for k, v := range c.WriteBytesByMount {
		d.WriteBytesByMount[k] = subU(v, before.WriteBytesByMount[k])
	}
	return d
}

// FsyncAvgMS는 구간 fsync/fdatasync 평균 지연(ms)이다. 호출이 없으면 unavailable.
func (c CgroupCounters) FsyncAvgMS() (float64, bool) {
	if c.FsyncCount == 0 {
		return 0, false
	}
	return float64(c.FsyncNS) / float64(c.FsyncCount) / 1e6, true
}

// RandomReadRatio는 판정 가능한 읽기 중 직전 읽기 끝과 이어지지 않은 읽기 비율이다.
func (c CgroupCounters) RandomReadRatio() (float64, bool) {
	n := c.ReadSeq + c.ReadRand
	if n == 0 {
		return 0, false
	}
	return float64(c.ReadRand) / float64(n), true
}

// HistBucket은 lhist 버킷이다(Max<0이면 상한 없는 overflow 버킷).
type HistBucket struct {
	Min   int64  `json:"min"`
	Max   int64  `json:"max"`
	Count uint64 `json:"count"`
}

// Hist는 블록 I/O 지연(µs) 분포다.
type Hist struct {
	Buckets []HistBucket `json:"buckets"`
}

func (h Hist) index() map[int64]int {
	m := map[int64]int{}
	for i, b := range h.Buckets {
		m[b.Min] = i
	}
	return m
}

// Add는 같은 Min 버킷끼리 합산한다.
func (h Hist) Add(o Hist) Hist {
	out := Hist{Buckets: append([]HistBucket(nil), h.Buckets...)}
	idx := out.index()
	for _, b := range o.Buckets {
		if i, ok := idx[b.Min]; ok {
			out.Buckets[i].Count += b.Count
		} else {
			out.Buckets = append(out.Buckets, b)
			idx[b.Min] = len(out.Buckets) - 1
		}
	}
	sort.Slice(out.Buckets, func(i, j int) bool { return out.Buckets[i].Min < out.Buckets[j].Min })
	return out
}

// Sub는 h-before delta다.
func (h Hist) Sub(before Hist) Hist {
	bi := before.index()
	out := Hist{}
	for _, b := range h.Buckets {
		c := b.Count
		if i, ok := bi[b.Min]; ok {
			c = subU(c, before.Buckets[i].Count)
		}
		out.Buckets = append(out.Buckets, HistBucket{b.Min, b.Max, c})
	}
	return out
}

// Percentile은 q 분위가 속한 버킷의 상한(µs)을 반환한다(overflow 버킷이면 하한). 표본이 없으면 unavailable.
func (h Hist) Percentile(q float64) (float64, bool) {
	v, _, ok := h.PercentileBound(q)
	return v, ok
}

// PercentileBound는 Percentile과 같되, 값이 overflow 버킷 하한(=실제 값의 하한)인지 함께 알려준다.
func (h Hist) PercentileBound(q float64) (float64, bool, bool) {
	var total uint64
	for _, b := range h.Buckets {
		total += b.Count
	}
	if total == 0 {
		return 0, false, false
	}
	target := q * float64(total)
	var run uint64
	for _, b := range h.Buckets {
		run += b.Count
		if float64(run) >= target && b.Count > 0 {
			if b.Max < 0 {
				return float64(b.Min), true, true
			}
			return float64(b.Max), false, true
		}
	}
	last := h.Buckets[len(h.Buckets)-1]
	return float64(last.Min), last.Max < 0, true
}

// Accumulator는 bpftrace -f json 출력(주기별 print+clear)을 누적 카운터로 합산한다. 동시 접근 안전.
type Accumulator struct {
	mu     sync.Mutex
	scalar map[string]map[uint64]uint64    // @readdir 등: cgroup -> 값
	mount  map[string]map[[2]uint64]uint64 // @rbytes/@wbytes: (cgroup,mnt) -> 값
	hists  map[uint64]Hist                 // @blk_us: dev -> hist
	seen   map[uint64]time.Time            // cgroup -> 마지막 갱신 시각(Prune 기준)
	now    func() time.Time
}

// NewAccumulator는 빈 누적기를 만든다.
func NewAccumulator() *Accumulator {
	return &Accumulator{scalar: map[string]map[uint64]uint64{}, mount: map[string]map[[2]uint64]uint64{}, hists: map[uint64]Hist{},
		seen: map[uint64]time.Time{}, now: time.Now}
}

// Prune은 idle 이상 갱신이 없고 keep이 거짓인 cgroup의 누적값을 지운다(노드 전체 cgroup이 쌓여 메모리가 무한 증가하는 것 방지).
// keep에는 등록 파드가 관측 중인 cgroup을 넘긴다 — 그 누적값이 사라지면 구간 차분이 음수(→0)가 되기 때문이다. 반환: 지운 cgroup 수.
func (a *Accumulator) Prune(idle time.Duration, keep func(uint64) bool) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	cut := a.now().Add(-idle)
	n := 0
	for id, at := range a.seen {
		if at.After(cut) || (keep != nil && keep(id)) {
			continue
		}
		delete(a.seen, id)
		for _, m := range a.scalar {
			delete(m, id)
		}
		for _, m := range a.mount {
			for k := range m {
				if k[0] == id {
					delete(m, k)
				}
			}
		}
		n++
	}
	return n
}

type bpfLine struct {
	Type string                     `json:"type"`
	Data map[string]json.RawMessage `json:"data"`
}

// Feed는 bpftrace JSON 한 줄을 반영한다. 알 수 없는 맵·형식은 무시한다.
func (a *Accumulator) Feed(line string) error {
	var l bpfLine
	if err := json.Unmarshal([]byte(line), &l); err != nil {
		return fmt.Errorf("bpftrace json: %w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for name, raw := range l.Data {
		switch {
		case l.Type == "map" && (name == "@rbytes" || name == "@wbytes"):
			var m map[string]uint64
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			if a.mount[name] == nil {
				a.mount[name] = map[[2]uint64]uint64{}
			}
			for k, v := range m {
				cg, mnt, ok := splitKey2(k)
				if ok {
					a.seen[cg] = a.now()
				}
				if ok {
					a.mount[name][[2]uint64{cg, mnt}] += v
				}
			}
		case l.Type == "map":
			var m map[string]uint64
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			if a.scalar[name] == nil {
				a.scalar[name] = map[uint64]uint64{}
			}
			for k, v := range m {
				if cg, err := strconv.ParseUint(k, 10, 64); err == nil {
					a.scalar[name][cg] += v
					a.seen[cg] = a.now()
				}
			}
		case l.Type == "hist" && name == "@blk_us":
			var m map[string][]struct {
				Min   int64  `json:"min"`
				Max   *int64 `json:"max"`
				Count uint64 `json:"count"`
			}
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			for k, buckets := range m {
				dev, err := strconv.ParseUint(k, 10, 64)
				if err != nil {
					continue
				}
				h := Hist{}
				for _, b := range buckets {
					max := int64(-1)
					if b.Max != nil {
						max = *b.Max
					}
					h.Buckets = append(h.Buckets, HistBucket{b.Min, max, b.Count})
				}
				a.hists[dev] = a.hists[dev].Add(h)
			}
		}
	}
	return nil
}

func splitKey2(k string) (uint64, uint64, bool) {
	x, y, ok := strings.Cut(k, ",")
	if !ok {
		return 0, 0, false
	}
	a, err1 := strconv.ParseUint(strings.TrimSpace(x), 10, 64)
	b, err2 := strconv.ParseUint(strings.TrimSpace(y), 10, 64)
	return a, b, err1 == nil && err2 == nil
}

// Cgroups는 주어진 cgroup id 집합(파드의 컨테이너들)의 누적 카운터 합이다.
func (a *Accumulator) Cgroups(ids []uint64) CgroupCounters {
	a.mu.Lock()
	defer a.mu.Unlock()
	set := map[uint64]bool{}
	for _, id := range ids {
		set[id] = true
	}
	c := CgroupCounters{ReadBytesByMount: map[uint64]uint64{}, WriteBytesByMount: map[uint64]uint64{}}
	sum := func(name string) uint64 {
		var s uint64
		for id := range set {
			s += a.scalar[name][id]
		}
		return s
	}
	c.Readdir, c.Getattr = sum("@readdir"), sum("@getattr")
	c.FsyncNS, c.FsyncCount = sum("@fsync_ns"), sum("@fsync_cnt")
	c.ReadSeq, c.ReadRand = sum("@rd_seq"), sum("@rd_rand")
	for k, v := range a.mount["@rbytes"] {
		if set[k[0]] {
			c.ReadBytesByMount[k[1]] += v
		}
	}
	for k, v := range a.mount["@wbytes"] {
		if set[k[0]] {
			c.WriteBytesByMount[k[1]] += v
		}
	}
	return c
}

// BlockHist는 디바이스(dev_t) 누적 지연 분포다.
func (a *Accumulator) BlockHist(dev uint64) Hist {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Hist{Buckets: append([]HistBucket(nil), a.hists[dev].Buckets...)}
}

// BpftraceKFuncUnsupported는 bpftrace stderr가 "BTF는 있으나 커널이 kfunc/kretfunc(trampoline)를 지원하지 않음"인지 판별한다.
// 이 경우 kfunc 프로브만 빼고 tracepoint 전용 프로그램으로 재기동한다.
func BpftraceKFuncUnsupported(stderr string) bool {
	return strings.Contains(stderr, "kfunc/kretfunc not available")
}
