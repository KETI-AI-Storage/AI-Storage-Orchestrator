package storagebackend

// Lustre 풀 사용량을 lfs 출력에서 읽는다. 노드 에이전트(읽기 전용)가 같은 파서를 쓴다.
//
// NVMe 는 풀 이름에 nvmepool, HDD 는 coldpool 이 들어 있을 때다. 표시자는 환경 변수로 바꿀 수 있다.
// 용량·여유만 실측이다. IOPS·처리량·지연은 lfs df 에 없으므로 만들지 않는다.
//
// Author: 미정 <미정>
// Created: 2026-11-03

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	EnvLustreDFFile     = "LUSTRE_LFS_DF_FILE"   // 있으면 lfs 를 실행하지 않고 이 파일을 읽는다
	EnvLustrePoolFile   = "LUSTRE_LFS_POOL_FILE" // pool_list 출력 파일
	EnvLustreMount      = "LUSTRE_MOUNT"         // 기본 /mnt/lustre. 파일 모드에서는 쓰지 않는다
	EnvLustreNVMeMarker = "LUSTRE_POOL_NVME"     // 기본 nvmepool
	EnvLustreHDDMarker  = "LUSTRE_POOL_HDD"      // 기본 coldpool
	EnvLustreBin        = "LUSTRE_LFS_BIN"       // 기본 lfs
)

var ostName = regexp.MustCompile(`OST(\d+)`)

// Lustre는 lfs df 와 lfs pool_list 로 풀 용량을 읽는 어댑터다.
type Lustre struct {
	dfFile, poolFile string
	mount, bin       string
	nvme, hdd        string
}

// NewLustre는 환경으로 어댑터를 만든다. 출력 파일이 없으면 노드에서 lfs 를 실행한다.
func NewLustre(env func(string) string) *Lustre {
	get := func(k, def string) string {
		v := strings.TrimSpace(env(k))
		if v == "" {
			return def
		}
		return v
	}
	return &Lustre{
		dfFile: strings.TrimSpace(env(EnvLustreDFFile)), poolFile: strings.TrimSpace(env(EnvLustrePoolFile)),
		mount: get(EnvLustreMount, "/mnt/lustre"), bin: get(EnvLustreBin, "lfs"),
		nvme: get(EnvLustreNVMeMarker, "nvmepool"), hdd: get(EnvLustreHDDMarker, "coldpool"),
	}
}

func (l *Lustre) Name() string { return AdapterLustre }

func (l *Lustre) Capabilities() Capabilities {
	return Capabilities{Adapter: AdapterLustre, Reason: "lfs df + pool_list, read only; capacity and free bytes only"}
}

func (l *Lustre) TierOf(context.Context, Volume) (TierInfo, error) {
	return TierInfo{}, &NotConnectedError{Adapter: AdapterLustre, Reason: "lustre adapter answers node pool usage, not a volume tier lookup"}
}

func (l *Lustre) VolumeIO(context.Context, Volume) (IOStats, error) {
	return IOStats{}, &NotConnectedError{Adapter: AdapterLustre, Reason: "lfs df has no per-volume I/O counters"}
}

func (l *Lustre) Hint(_ context.Context, req HintRequest) (HintResult, error) {
	reason := "lustre adapter does not send hints"
	return HintResult{Adapter: AdapterLustre, Kind: req.Kind, Status: StatusNotConnected, Reason: reason, Dataset: req.Dataset}, &NotConnectedError{Adapter: AdapterLustre, Reason: reason}
}

// QueryNodeStorage는 이 노드에서 본 공유 풀의 용량·여유를 티어로 돌려준다.
func (l *Lustre) QueryNodeStorage(ctx context.Context, node string) (NodeStorage, error) {
	df, pools, err := l.texts(ctx)
	if err != nil {
		return NodeStorage{}, err
	}
	tiers, unmapped, err := ParseLFS(df, pools, l.nvme, l.hdd)
	if err != nil {
		return NodeStorage{}, err
	}
	ns := NodeStorage{Node: node, Source: SourceBackend, ObservedAt: time.Now(),
		Quality: NodeQuality{StorageNodeID: QualityMissing, RackID: QualityMissing}, Tiers: tiers}
	if len(unmapped) > 0 {
		ns.Reason = "unmapped pools: " + strings.Join(unmapped, ",")
	}
	return ns, nil
}

func (l *Lustre) texts(ctx context.Context) (string, string, error) {
	if l.dfFile != "" || l.poolFile != "" {
		if l.dfFile == "" || l.poolFile == "" {
			return "", "", fmt.Errorf("lustre fixture needs both %s and %s", EnvLustreDFFile, EnvLustrePoolFile)
		}
		df, err := os.ReadFile(l.dfFile)
		if err != nil {
			return "", "", err
		}
		pools, err := os.ReadFile(l.poolFile)
		if err != nil {
			return "", "", err
		}
		return string(df), string(pools), nil
	}
	df, err := l.exec(ctx, "df", l.mount)
	if err != nil {
		return "", "", err
	}
	// 파일시스템 이름은 df 에 없다. pool_list 는 마운트의 파일시스템을 받는다.
	fs, err := l.exec(ctx, "getname", l.mount)
	if err != nil {
		return "", "", err
	}
	name := firstField(fs)
	pools, err := l.exec(ctx, "pool_list", name)
	if err != nil {
		return "", "", err
	}
	return df, pools, nil
}

func (l *Lustre) exec(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, l.bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("lfs %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func firstField(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

type ostUse struct{ total, used, free int64 }

// ParseLFS는 lfs df 와 lfs pool_list 텍스트를 티어 용량으로 모은다.
//
// 반환하는 unmapped 는 표시자에 안 걸린 풀 이름이다. 그 풀의 용량은 티어에 넣지 않는다.
func ParseLFS(df, pools, nvmeMarker, hddMarker string) ([]TierStorage, []string, error) {
	uses, err := parseDF(df)
	if err != nil {
		return nil, nil, err
	}
	byPool, err := parsePools(pools)
	if err != nil {
		return nil, nil, err
	}
	acc := map[string]*tierAcc{}
	var unmapped []string
	for pool, osts := range byPool {
		tier := poolTier(pool, nvmeMarker, hddMarker)
		if tier == "" {
			unmapped = append(unmapped, pool)
			continue
		}
		a := acc[tier]
		if a == nil {
			a = &tierAcc{tier: tier}
			acc[tier] = a
		}
		for _, ost := range osts {
			u, ok := uses[ost]
			if !ok {
				return nil, nil, fmt.Errorf("pool %s OST%s is not in lfs df", pool, ost)
			}
			a.total += u.total
			a.used += u.used
			a.free += u.free
		}
	}
	var out []TierStorage
	for _, name := range []string{"NVME", "HDD"} {
		a := acc[name]
		if a == nil {
			continue
		}
		total, free := a.total, a.free
		out = append(out, TierStorage{
			Tier: name, CapacityBytes: &total, FreeBytes: &free,
			Quality: TierQuality{CapacityBytes: QualityMeasured, FreeBytes: QualityMeasured,
				MaxIOPS: QualityMissing, MaxThroughputBps: QualityMissing, CacheHitRatio: QualityMissing,
				QueueDepth: QualityMissing, LatencyMs: QualityMissing},
		})
	}
	if len(out) == 0 {
		return nil, unmapped, fmt.Errorf("no pool matched %s or %s", nvmeMarker, hddMarker)
	}
	return out, unmapped, nil
}

type tierAcc struct {
	tier              string
	total, used, free int64
}

func poolTier(pool, nvme, hdd string) string {
	p := strings.ToLower(pool)
	if nvme != "" && strings.Contains(p, strings.ToLower(nvme)) {
		return "NVME"
	}
	if hdd != "" && strings.Contains(p, strings.ToLower(hdd)) {
		return "HDD"
	}
	return ""
}

func parseDF(text string) (map[string]ostUse, error) {
	out := map[string]ostUse{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		m := ostName.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		fields := strings.Fields(line)
		nums := make([]int64, 0, 3)
		for _, f := range fields {
			f = strings.TrimSuffix(f, "%")
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil {
				continue
			}
			// Use% 는 100 이하다. 용량 열은 그보다 크다. 1 이하는 인덱스로 본다.
			if n > 100 {
				nums = append(nums, n)
			}
		}
		if len(nums) < 2 {
			return nil, fmt.Errorf("OST%s line has no byte columns: %s", m[1], line)
		}
		// lfs df 의 1K-blocks, Used, Available.
		u := ostUse{total: nums[0] * 1024, used: nums[1] * 1024}
		if len(nums) >= 3 {
			u.free = nums[2] * 1024
		} else {
			u.free = u.total - u.used
		}
		out[m[1]] = u
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("lfs df has no OST lines")
	}
	return out, nil
}

func parsePools(text string) (map[string][]string, error) {
	out := map[string][]string{}
	var cur string
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		raw := sc.Text()
		trim := strings.TrimSpace(raw)
		if trim == "" || strings.HasPrefix(trim, "Pools from") {
			continue
		}
		if m := ostName.FindStringSubmatch(trim); m != nil && (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") || strings.Contains(trim, "OST")) {
			if cur == "" {
				return nil, fmt.Errorf("OST line before a pool name: %s", trim)
			}
			out[cur] = append(out[cur], m[1])
			continue
		}
		cur = trim
		if _, ok := out[cur]; !ok {
			out[cur] = nil
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("lfs pool_list has no pools")
	}
	return out, nil
}
