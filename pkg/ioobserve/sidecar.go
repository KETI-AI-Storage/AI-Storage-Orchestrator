package ioobserve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// SidecarConfig는 웹훅이 주입한 관측 사이드카 설정이다.
type SidecarConfig struct {
	Identity  Identity
	ProcRoot  string        // 공유 PID 네임스페이스의 /proc
	AgentURL  string        // http://<hostIP>:<port> (노드 에이전트)
	OrchURL   string        // 오케스트레이터 base URL
	Window    time.Duration // 수집 주기(규격 60초)
	ScanEvery time.Duration // 볼륨 스캔 주기(피크 추적)
	HTTP      *http.Client
	SelfPID   int
	Profile   EnvProfile // 환경별 측정 불가 사유(env, 웹훅이 주입)
	// Gluesys는 글루시스 Redis 연동 설정이다(기본 off).
	Gluesys GluesysOptions
	// LustreJobID는 웹훅이 남긴 애노테이션 keti.apollo/lustre-jobid 값이다(글루시스 job_name 과 같다).
	LustreJobID string
	// TierMax는 KETI 가 측정해 설정으로 넣은 티어 성능 상한이다(비면 지금과 같다).
	TierMax TierMaxConfig
}

// ParseVolumeSpecs는 웹훅 애노테이션(keti.apollo/volume-mounts) JSON을 읽는다.
func ParseVolumeSpecs(raw string) ([]VolumeSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var v []VolumeSpec
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, fmt.Errorf("volume-mounts annotation: %w", err)
	}
	return v, nil
}

// ParseDownwardAnnotations는 downward API annotations 파일(key="value" 줄)을 맵으로 읽는다.
func ParseDownwardAnnotations(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if uq, err := strconv.Unquote(strings.TrimSpace(v)); err == nil {
			v = uq
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}

// readProcIO는 공유 PID 네임스페이스에서 자기 자신과 pause(sandbox) 프로세스를 뺀 /proc/<pid>/io를 합산한다.
// pause 판별은 comm으로 한다(shareProcessNamespace가 꺼져 있으면 pid 1이 워크로드 자신이다).
func readProcIO(procRoot string, self int) (*ProcIO, string) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, "/proc를 읽지 못함"
	}
	var sum ProcIO
	n, denied := 0, 0
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		if comm, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "comm")); err == nil && strings.TrimSpace(string(comm)) == "pause" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "io"))
		if err != nil {
			denied++
			continue
		}
		p, err := ParseProcIO(string(b))
		if err != nil {
			continue
		}
		sum = sum.Add(p)
		n++
	}
	if n == 0 {
		if denied > 0 {
			return nil, "워크로드 /proc/<pid>/io 접근 거부(공유 PID 네임스페이스·동일 UID 필요)"
		}
		return nil, "공유 PID 네임스페이스에 워크로드 프로세스 없음(shareProcessNamespace 미설정 또는 종료)"
	}
	return &sum, ""
}

func scanVolumes(vols []VolumeSpec) []VolumeScan {
	var out []VolumeScan
	for _, v := range vols {
		vs := VolumeScan{MountPath: v.MountPath}
		if s, err := ScanSizeBuckets(v.MountPath); err == nil {
			vs.Scan = &s
		} else {
			vs.ScanReason = "볼륨 마운트 스캔 실패: " + err.Error()
		}
		if t, a, err := statfs(v.MountPath); err == nil {
			vs.TotalBytes, vs.AvailBytes = &t, &a
		} else {
			vs.StatfsReason = "statvfs 실패: " + err.Error()
		}
		out = append(out, vs)
	}
	return out
}

func (c SidecarConfig) agentCounters(ctx context.Context) (*AgentCounters, string) {
	if c.AgentURL == "" {
		return nil, "노드 에이전트 주소 미설정(HOST_IP 없음)"
	}
	var mounts []string
	for _, v := range c.Identity.Volumes {
		mounts = append(mounts, v.MountPath)
	}
	u := fmt.Sprintf("%s/v1/pods/%s/counters?mounts=%s", strings.TrimRight(c.AgentURL, "/"), c.Identity.PodUID, url.QueryEscape(strings.Join(mounts, ",")))
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, "노드 에이전트(io-observer node) 미응답으로 커널 카운터 없음"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("노드 에이전트 응답 오류 HTTP %d", resp.StatusCode)
	}
	var ac AgentCounters
	if err := json.NewDecoder(resp.Body).Decode(&ac); err != nil {
		return nil, "노드 에이전트 응답 해석 실패"
	}
	return &ac, ""
}

// Observe는 현재 시점 관측을 만든다.
func (c SidecarConfig) Observe(ctx context.Context) Observation {
	o := Observation{At: time.Now()}
	o.ProcIO, o.ProcReason = readProcIO(c.ProcRoot, c.SelfPID)
	if b, err := os.ReadFile(filepath.Join(c.ProcRoot, "self", "net", "dev")); err == nil {
		if nd, err := ParseNetDev(string(b)); err == nil {
			o.Net = &nd
		}
	}
	if o.Net == nil {
		o.NetReason = "파드 네트워크 네임스페이스 net/dev를 읽지 못함"
	}
	o.Agent, o.AgentReason = c.agentCounters(ctx)
	o.Scans = scanVolumes(c.Identity.Volumes)
	return o
}

func totalScanBytes(scans []VolumeScan) float64 {
	t := 0.0
	for _, s := range scans {
		if s.Scan != nil {
			t += float64(s.Scan.TotalBytes)
		}
	}
	return t
}

// Post는 스냅샷을 오케스트레이터 P1 인제스트로 보낸다.
func (c SidecarConfig) Post(ctx context.Context, body []byte) error {
	if c.OrchURL == "" {
		return fmt.Errorf("ORCH_URL 미설정")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.OrchURL, "/")+"/api/v1/storage-snapshots", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("snapshot ingest HTTP %d", resp.StatusCode)
	}
	return nil
}

// Run은 주기마다 구간 스냅샷을 만들어 전송하고, 종료 신호(ctx 취소) 시 마지막 구간을 전송한다.
func (c SidecarConfig) Run(ctx context.Context) {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if c.Window <= 0 {
		// 잘못된 설정으로 panic(→ 네이티브 사이드카 CrashLoop)하지 않고 수집을 하지 않는다는 사유만 남긴다.
		log.Printf("[io-observer] invalid collection window %s (WINDOW must be > 0): snapshots disabled", c.Window)
		<-ctx.Done()
		return
	}
	if c.ScanEvery <= 0 || c.ScanEvery > c.Window {
		c.ScanEvery = c.Window
	}
	seq := 0
	gl := c.newGluesysReader()
	if gl != nil {
		log.Printf("[io-observer] gluesys metrics %s lustre_jobid=%s", c.Gluesys, c.LustreJobID)
	}
	before := c.Observe(ctx)
	peak := totalScanBytes(before.Scans)
	windowEnd := time.NewTimer(c.Window)
	scanTick := time.NewTicker(c.ScanEvery)
	defer scanTick.Stop()
	emit := func(final bool) {
		// 종료 시에는 별도 컨텍스트로 마지막 관측·전송을 마친다.
		ectx := ctx
		if final {
			var cancel context.CancelFunc
			ectx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
		}
		after := c.Observe(ectx)
		if t := totalScanBytes(after.Scans); t > peak {
			peak = t
		}
		seq++
		p := peak
		opt := AssembleOptions{NominalWindow: c.Window, Seq: seq, PeakVolumeBytes: &p, Profile: c.Profile, TierMax: c.TierMax}
		if gl != nil {
			// Redis 질의 실패·지연은 칸별 사유로만 남고 스냅샷 생성을 막지 않는다.
			opt.Gluesys = gl.Read(ectx, c.LustreJobID, before.At, after.At)
		}
		snap := Assemble(c.Identity, before, after, opt)
		body, _ := json.Marshal(snap)
		if err := c.Post(ectx, body); err != nil {
			log.Printf("[io-observer] snapshot %s post failed: %v", snap.SnapshotID, err)
		} else {
			log.Printf("trace_id=%s [P1] snapshot %s posted status=%s window=%.0fs final=%v", c.Identity.TraceID, snap.SnapshotID, snap.CollectionStatus, snap.WindowSeconds, final)
		}
		before, peak = after, totalScanBytes(after.Scans)
	}
	for {
		select {
		case <-ctx.Done():
			emit(true)
			return
		case <-scanTick.C:
			if t := totalScanBytes(scanVolumes(c.Identity.Volumes)); t > peak {
				peak = t
			}
			// 노드 에이전트가 워크로드 컨테이너의 cgroup·마운트를 실행 중에 보게 한다(짧은 단계 대비, 결과는 구간 끝에 다시 읽음).
			_, _ = c.agentCounters(ctx)
		case <-windowEnd.C:
			emit(false)
			windowEnd.Reset(c.Window)
		}
	}
}
