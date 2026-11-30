package storagebackend

// 글루시스 관리 API 의 GET 만 호출한다. 계정(토큰 파일)이 없으면 요청을 보내지 않는다.
//
// 응답에서 풀 이름과 capacity_bytes, used_bytes(또는 free_bytes)가 있을 때만 티어를 채운다.
// 그 필드가 없으면 용량을 만들지 않고 사유만 남긴다. 토큰 값은 로그에 쓰지 않는다.
//
// Author: 미정 <미정>
// Created: 2026-11-03

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	EnvGluesysBase      = "GLUESYS_API_BASE"
	EnvGluesysTokenFile = "GLUESYS_API_TOKEN_FILE"
	EnvGluesysCluster   = "GLUESYS_API_CLUSTER" // 비우면 cluster/list 의 첫 이름
	EnvGluesysNVMe      = "GLUESYS_POOL_NVME"   // 기본 nvmepool
	EnvGluesysHDD       = "GLUESYS_POOL_HDD"    // 기본 coldpool
)

// ErrPushOnly는 값을 폴링하지 않는 어댑터다. writer 는 이 오류에서 CR 을 덮어쓰지 않는다.
var ErrPushOnly = fmt.Errorf("node storage values arrive by push")

// GluesysAPI는 조회 계정이 있을 때만 GET 을 보낸다.
type GluesysAPI struct {
	base, token, cluster, nvme, hdd string
	client                          *http.Client
}

// NewGluesysAPI는 토큰 파일이 없거나 비어 있으면 요청을 보내지 않는 어댑터를 만든다.
func NewGluesysAPI(env func(string) string) (*GluesysAPI, error) {
	g := &GluesysAPI{
		base:    strings.TrimRight(strings.TrimSpace(env(EnvGluesysBase)), "/"),
		cluster: strings.TrimSpace(env(EnvGluesysCluster)),
		client:  &http.Client{Timeout: 10 * time.Second},
	}
	g.nvme = strings.TrimSpace(env(EnvGluesysNVMe))
	if g.nvme == "" {
		g.nvme = "nvmepool"
	}
	g.hdd = strings.TrimSpace(env(EnvGluesysHDD))
	if g.hdd == "" {
		g.hdd = "coldpool"
	}
	path := strings.TrimSpace(env(EnvGluesysTokenFile))
	if path == "" {
		return g, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvGluesysTokenFile, err)
	}
	g.token = strings.TrimSpace(string(b))
	return g, nil
}

func (g *GluesysAPI) Name() string { return AdapterGluesysAPI }

func (g *GluesysAPI) inactive() bool { return g.token == "" || g.base == "" }

func (g *GluesysAPI) Capabilities() Capabilities {
	reason := "GET lustre/cluster only; no account configured"
	if !g.inactive() {
		reason = "GET lustre/cluster; account configured"
	}
	return Capabilities{Adapter: AdapterGluesysAPI, Reason: reason}
}

func (g *GluesysAPI) TierOf(context.Context, Volume) (TierInfo, error) {
	return TierInfo{}, &NotConnectedError{Adapter: AdapterGluesysAPI, Reason: "volume tier lookup is not a GET of the cluster list"}
}

func (g *GluesysAPI) VolumeIO(context.Context, Volume) (IOStats, error) {
	return IOStats{}, &NotConnectedError{Adapter: AdapterGluesysAPI, Reason: "no per-volume I/O in the configured GET paths"}
}

func (g *GluesysAPI) Hint(_ context.Context, req HintRequest) (HintResult, error) {
	reason := "gluesys-api adapter does not send hints"
	return HintResult{Adapter: AdapterGluesysAPI, Kind: req.Kind, Status: StatusNotConnected, Reason: reason, Dataset: req.Dataset}, &NotConnectedError{Adapter: AdapterGluesysAPI, Reason: reason}
}

// QueryNodeStorage는 계정이 없으면 HTTP 를 호출하지 않는다.
func (g *GluesysAPI) QueryNodeStorage(ctx context.Context, node string) (NodeStorage, error) {
	if g.inactive() {
		return missingNodeStorage(node, SourceNone, "gluesys-api inactive: base URL or token file is empty; no request sent"), &NotConnectedError{Adapter: AdapterGluesysAPI, Reason: "no account"}
	}
	cluster := g.cluster
	if cluster == "" {
		names, err := g.clusterNames(ctx)
		if err != nil {
			return NodeStorage{}, err
		}
		if len(names) == 0 {
			return missingNodeStorage(node, SourceBackend, "lustre/cluster/list returned no cluster"), nil
		}
		cluster = names[0]
	}
	body, err := g.get(ctx, "/lustre/cluster/"+url.PathEscape(cluster)+"/volume/list")
	if err != nil {
		return NodeStorage{}, err
	}
	tiers, reason, err := tiersFromVolumeList(body, g.nvme, g.hdd)
	if err != nil {
		return NodeStorage{}, err
	}
	return NodeStorage{Node: node, Source: SourceBackend, ObservedAt: time.Now(), Reason: reason, Tiers: tiers,
		Quality: NodeQuality{StorageNodeID: QualityMissing, RackID: QualityMissing}}, nil
}

func (g *GluesysAPI) clusterNames(ctx context.Context) ([]string, error) {
	body, err := g.get(ctx, "/lustre/cluster/list")
	if err != nil {
		return nil, err
	}
	var doc struct {
		Clusters []struct {
			Name string `json:"name"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("cluster/list: %w", err)
	}
	var names []string
	for _, c := range doc.Clusters {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	return names, nil
}

func (g *GluesysAPI) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	res, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", path, res.StatusCode)
	}
	return b, nil
}

// volumePool은 우리가 읽는 필드만 담는다. 다른 필드는 무시한다.
type volumePool struct {
	Name          string `json:"name"`
	Tier          string `json:"tier"`
	CapacityBytes *int64 `json:"capacity_bytes"`
	UsedBytes     *int64 `json:"used_bytes"`
	FreeBytes     *int64 `json:"free_bytes"`
}

func tiersFromVolumeList(body []byte, nvme, hdd string) ([]TierStorage, string, error) {
	var doc struct {
		Volumes []volumePool `json:"volumes"`
		Pools   []volumePool `json:"pools"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, "", fmt.Errorf("volume/list: %w", err)
	}
	rows := doc.Volumes
	if len(rows) == 0 {
		rows = doc.Pools
	}
	acc := map[string]*tierAcc{}
	var skipped []string
	for _, row := range rows {
		tier := row.Tier
		if tier == "" {
			tier = poolTier(row.Name, nvme, hdd)
		}
		if tier != "NVME" && tier != "HDD" {
			if row.Name != "" {
				skipped = append(skipped, row.Name)
			}
			continue
		}
		if row.CapacityBytes == nil {
			skipped = append(skipped, row.Name)
			continue
		}
		free := row.FreeBytes
		if free == nil && row.UsedBytes != nil {
			v := *row.CapacityBytes - *row.UsedBytes
			free = &v
		}
		if free == nil {
			skipped = append(skipped, row.Name)
			continue
		}
		a := acc[tier]
		if a == nil {
			a = &tierAcc{tier: tier}
			acc[tier] = a
		}
		a.total += *row.CapacityBytes
		a.free += *free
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
	reason := ""
	if len(out) == 0 {
		reason = "volume list has no pool capacity fields for the configured tier markers"
	} else if len(skipped) > 0 {
		reason = "skipped pools without a tier or capacity: " + strings.Join(skipped, ",")
	}
	return out, reason, nil
}

// PushOnly는 CR 을 폴링으로 쓰지 않는다. 값은 push 핸들러가 기록한다.
type PushOnly struct{}

// NewPushOnly는 조회를 하지 않는 어댑터다.
func NewPushOnly() *PushOnly { return &PushOnly{} }

func (p *PushOnly) Name() string { return AdapterPush }

func (p *PushOnly) Capabilities() Capabilities {
	return Capabilities{Adapter: AdapterPush, Reason: "values are pushed; this adapter does not poll"}
}

func (p *PushOnly) TierOf(context.Context, Volume) (TierInfo, error) {
	return TierInfo{}, ErrPushOnly
}

func (p *PushOnly) VolumeIO(context.Context, Volume) (IOStats, error) {
	return IOStats{}, ErrPushOnly
}

func (p *PushOnly) Hint(_ context.Context, req HintRequest) (HintResult, error) {
	return HintResult{Adapter: AdapterPush, Kind: req.Kind, Status: StatusNotConnected, Reason: "push adapter does not send hints", Dataset: req.Dataset}, ErrPushOnly
}

func (p *PushOnly) QueryNodeStorage(context.Context, string) (NodeStorage, error) {
	return NodeStorage{}, ErrPushOnly
}
