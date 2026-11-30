// Package ioobserve의 테스트는 관측값의 출처와 가용성 표기를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package ioobserve

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func u64(v uint64) *uint64 { return &v }

func ident() Identity {
	return Identity{TraceID: "tr-1", ContextID: "ctx-1", Namespace: "kubeflow-user-example-com", PodName: "train-0", Node: "ai-storage-master",
		PodUID: "uid-1", WorkflowUID: "wf-1", StageID: "train", JobName: "train-job",
		Volumes: []VolumeSpec{{PVC: "ai-storage-tier-nvme", MountPath: "/tier-nvme"}, {PVC: "ai-storage-tier-hdd", MountPath: "/tier-hdd"}}}
}

func obs(t0 time.Time, sec int, scale uint64) Observation {
	at := t0.Add(time.Duration(sec) * time.Second)
	nfs := func(p string, id uint64, r, w uint64) MountCounters {
		return MountCounters{Path: p, MountID: id, FSType: "nfs4", Source: "10.0.4.80:/mnt/nfs-volume/x", ReadBytes: u64(r), WriteBytes: u64(w),
			Events: map[string]int64{"open": int64(scale), "readdir": int64(scale)}, Device: "sda"}
	}
	return Observation{
		At:     at,
		ProcIO: &ProcIO{RChar: 1000 * scale, WChar: 500 * scale, ReadBytes: 400 * scale, WriteBytes: 500 * scale},
		Net:    &NetDev{RxBytes: 100 * scale, TxBytes: 50 * scale},
		Agent: &AgentCounters{Node: "ai-storage-master", At: at, PodUID: "uid-1",
			IOStat:         &CgroupIOStat{RBytes: 0, WBytes: 0, Devices: 0},
			PressureSomeUS: u64(2000 * scale),
			BPF: &CgroupCounters{Readdir: 3 * scale, Getattr: 10 * scale, FsyncNS: 2000000 * scale, FsyncCount: scale, ReadSeq: 3 * scale, ReadRand: scale,
				ReadBytesByMount: map[uint64]uint64{}, WriteBytesByMount: map[uint64]uint64{}},
			Mounts: []MountCounters{nfs("/tier-nvme", 1201, 700*scale, 400*scale), nfs("/tier-hdd", 1202, 300*scale, 0)},
			Devices: []BlockDevice{{Name: "sda", DevT: 8388608, Rotational: true,
				Stat:      BlockStat{Reads: 100 * scale, ReadSectors: 800 * scale, ReadTicksMS: 50 * scale, Writes: 100 * scale, WriteSectors: 800 * scale, WriteTicksMS: 150 * scale, TimeInQueueMS: 3000 * scale},
				LatencyUS: Hist{Buckets: []HistBucket{{Min: 0, Max: 99, Count: 90 * scale}, {Min: 100, Max: 199, Count: 10 * scale}}}}},
		},
		Scans: []VolumeScan{
			{MountPath: "/tier-nvme", Scan: &SizeScan{Buckets: map[string]int64{"lt_4k": 3, "4k_64k": 1, "64k_1m": 0, "1m_64m": 0, "ge_64m": 0}, Files: 4, TotalBytes: int64(1000 * scale)}, TotalBytes: u64(900e9), AvailBytes: u64(255e9)},
			{MountPath: "/tier-hdd", Scan: &SizeScan{Buckets: map[string]int64{"lt_4k": 0, "4k_64k": 0, "64k_1m": 0, "1m_64m": 4, "ge_64m": 0}, Files: 4, TotalBytes: int64(5000 * scale)}, TotalBytes: u64(900e9), AvailBytes: u64(255e9)},
		},
	}
}

func val(t *testing.T, name string, s *types.MetricSample) float64 {
	t.Helper()
	if s == nil || s.Value == nil {
		t.Fatalf("%s: no value (%+v)", name, s)
	}
	return *s.Value
}

// TestAssembleFullObservationNFS는 NFS 환경의 관측값과 proxy 표기를 검증한다.
func TestAssembleFullObservationNFS(t *testing.T) {
	t0 := time.Unix(1000, 0)
	snap := Assemble(ident(), obs(t0, 0, 1), obs(t0, 60, 3), AssembleOptions{NominalWindow: 60 * time.Second, Seq: 1})
	m := snap.Metrics
	if snap.CollectionStatus != "ok" || snap.WindowSeconds != 60 || snap.TraceID != "tr-1" || snap.PVC != "ai-storage-tier-nvme" {
		t.Fatalf("header = %s %v %s %s", snap.CollectionStatus, snap.WindowSeconds, snap.TraceID, snap.PVC)
	}
	if val(t, "app_read", m.AppReadBytes) != 2000 || val(t, "app_write", m.AppWriteBytes) != 1000 {
		t.Fatal("app bytes")
	}
	// NFS의 프로세스 스토리지 계층 바이트는 OST 통계와 달라 수치가 있어도 proxy여야 한다.
	if v := *m.RWAmplification.Value; math.Abs(v-0.6) > 1e-9 || m.RWAmplification.Scope != "pod" || !strings.Contains(m.RWAmplification.Source, "/proc/<pid>/io") || m.RWAmplification.Availability != "partial" || m.RWAmplification.Quality != "proxy" || m.RWAmplification.Reason == "" {
		t.Fatalf("amp = %+v", m.RWAmplification)
	}
	if val(t, "net", m.NetworkTransferBytes) != 300 || val(t, "iowait", m.IOWaitMS) != 4 {
		t.Fatal("net/iowait")
	}
	if v := *m.StorageWaitRatio.Value; math.Abs(v-4.0/60000) > 1e-12 {
		t.Fatalf("storage wait = %v", v)
	}
	// NFS 볼륨: 파드 cgroup io.stat은 블록 I/O를 계상하지 못한다 → partial + 사유
	if m.DeviceReadBytes.Availability != "partial" || m.DeviceReadBytes.Reason != ReasonNFSBlockNotCharged {
		t.Fatalf("device bytes = %+v", m.DeviceReadBytes)
	}
	if m.QueueDepth.Availability != "unavailable" || m.QueueDepth.Reason != ReasonBlockNotAttributable {
		t.Fatalf("queue = %+v", m.QueueDepth)
	}
	if m.MaxIOPS.Availability != "unavailable" || m.MaxIOPS.Reason != DefaultCalibrationReason {
		t.Fatalf("max_iops = %+v", m.MaxIOPS)
	}
	if v := val(t, "fsync", m.FsyncAvgLatencyMS); v != 2 || *m.FsyncLatencyMS.Value != 2 {
		t.Fatalf("fsync = %v", v)
	}
	if val(t, "readdir", m.ReaddirCount) != 6 || val(t, "getattr", m.GetattrCount) != 20 || val(t, "metadata", &m.MetadataOps) != 26 {
		t.Fatal("metadata")
	}
	if v := val(t, "random", m.RandomReadRatio); v != 0.25 {
		t.Fatalf("random = %v", v)
	}
	if m.CacheHitRatio.Availability != "partial" || m.CacheHitRatio.Reason != ReasonNoStorageCache || m.CacheHitRatio.Quality != "proxy" {
		t.Fatalf("cache = %+v", m.CacheHitRatio)
	}
	if m.TierTotalBytes.Availability != "partial" || m.TierTotalBytes.Reason != ReasonNFSExportStatvfs {
		t.Fatalf("tier total = %+v", m.TierTotalBytes)
	}
	// 소형 파일: (3+1+0)/8
	if v := *m.SmallFileRatio.Value; v != 0.5 {
		t.Fatalf("small = %v", v)
	}
	// 볼륨별 분리
	if len(snap.Volumes) != 2 {
		t.Fatalf("volumes = %+v", snap.Volumes)
	}
	v0 := snap.Volumes[0]
	if v0.PVC != "ai-storage-tier-nvme" || *v0.Metrics["app_read_bytes"].Value != 1400 || *v0.Metrics["app_write_bytes"].Value != 800 {
		t.Fatalf("vol0 = %+v", v0.Metrics)
	}
	if rd := v0.Metrics["readdir_count"]; rd.Availability != "partial" || rd.Reason != ReasonFanotifyLowerBound || *rd.Value != 2 {
		t.Fatalf("vol readdir = %+v", rd)
	}
	if ga := v0.Metrics["getattr_count"]; ga.Availability != "unavailable" || ga.Reason != ReasonNoGetattrEvent {
		t.Fatalf("vol getattr = %+v", ga)
	}
	if v0.FileCountBySizeBucket == nil || v0.FileCountBySizeBucket.Buckets["lt_4k"] != 3 || v0.IOEvents == nil || !v0.IOEvents.LowerBound {
		t.Fatalf("vol buckets/events = %+v %+v", v0.FileCountBySizeBucket, v0.IOEvents)
	}
	// 노드 디바이스: Δreads 200 + Δwrites 200 over 60s, 지연 (100+300)/400ms, 대기열 6000/60000
	n := snap.NodeMetrics
	if n == nil || n.Device != "sda" || !n.Rotational {
		t.Fatalf("node = %+v", n)
	}
	if v := *n.Metrics["avg_io_latency_ms"].Value; v != 1 || n.Metrics["avg_io_latency_ms"].Scope != "node" {
		t.Fatalf("node lat = %v", v)
	}
	if v := *n.Metrics["io_latency_p95_ms"].Value; v != 0.199 {
		t.Fatalf("node p95 = %v", v)
	}
	if v := *n.Metrics["queue_depth"].Value; math.Abs(v-0.1) > 1e-9 {
		t.Fatalf("node queue = %v", v)
	}
	if n.Metrics["max_iops"].Reason != DefaultCalibrationReason {
		t.Fatalf("node max_iops = %+v", n.Metrics["max_iops"])
	}
	// 식별자
	c := snap.Connection
	if c == nil || c.PodUID != "uid-1" || c.StorageNodeID.Reason != DefaultTopologyReason || c.RackID.Reason != DefaultTopologyReason ||
		!strings.Contains(c.LustreJobID.Reason, "fstype=nfs4") || c.FID.Reason == "" {
		t.Fatalf("connection = %+v", c)
	}
	if len(c.Volumes) != 2 || c.Volumes[1].MountPath != "/tier-hdd" {
		t.Fatalf("connection vols = %+v", c.Volumes)
	}
	for name, s := range allSamples(snap) {
		if s.Availability == "" || s.Source == "" {
			t.Fatalf("%s incomplete: %+v", name, s)
		}
		if s.Availability != "available" && s.Reason == "" {
			t.Fatalf("%s %s without reason", name, s.Availability)
		}
		if s.Availability == "available" && s.Value == nil {
			t.Fatalf("%s available without value", name)
		}
	}
}

// TestAssembleWithoutAgentIsPartialWithReasons는 에이전트 부재 사유를 검증한다.
func TestAssembleWithoutAgentIsPartialWithReasons(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a, b := obs(t0, 0, 1), obs(t0, 60, 2)
	a.Agent, b.Agent = nil, nil
	a.AgentReason, b.AgentReason = "노드 에이전트 응답 없음", "노드 에이전트 응답 없음"
	snap := Assemble(ident(), a, b, AssembleOptions{NominalWindow: 60 * time.Second})
	if snap.CollectionStatus != "partial" {
		t.Fatalf("status = %s", snap.CollectionStatus)
	}
	if snap.Metrics.IOWaitMS.Availability != "unavailable" || !strings.Contains(snap.Metrics.IOWaitMS.Reason, "노드 에이전트") {
		t.Fatalf("iowait = %+v", snap.Metrics.IOWaitMS)
	}
	if snap.Metrics.AppReadBytes.Availability != "available" {
		t.Fatal("sidecar-local app bytes must still be measured")
	}
	if snap.NodeMetrics != nil && snap.NodeMetrics.Metrics["avg_io_latency_ms"].Availability == "available" {
		t.Fatal("node metrics without agent")
	}
}

// TestAssembleStaleWindowAndNoAppBytes는 stale 구간과 빈 요청량을 검증한다.
func TestAssembleStaleWindowAndNoAppBytes(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a := obs(t0, 0, 1)
	b := obs(t0, 200, 1) // 카운터 변화 없음 + 지연된 구간
	snap := Assemble(ident(), a, b, AssembleOptions{NominalWindow: 60 * time.Second})
	if snap.CollectionStatus != "stale" {
		t.Fatalf("status = %s", snap.CollectionStatus)
	}
	if snap.Metrics.RWAmplification.Availability != "unavailable" || snap.Metrics.RWAmplification.Reason == "" {
		t.Fatalf("amp without app bytes = %+v", snap.Metrics.RWAmplification)
	}
}

// TestAssembleBlockBackedVolumeDeviceBytesProxy는 블록 카운터의 OST proxy 표기를 검증한다.
func TestAssembleBlockBackedVolumeDeviceBytesProxy(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a, b := obs(t0, 0, 1), obs(t0, 60, 2)
	for _, o := range []*Observation{&a, &b} {
		for i := range o.Agent.Mounts {
			o.Agent.Mounts[i].FSType = "ext4"
			o.Agent.Mounts[i].Source = "/dev/sdb1"
		}
	}
	a.Agent.IOStat = &CgroupIOStat{RBytes: 100, WBytes: 200, RIOs: 1, WIOs: 2, Devices: 1}
	b.Agent.IOStat = &CgroupIOStat{RBytes: 700, WBytes: 1400, RIOs: 61, WIOs: 122, Devices: 1}
	snap := Assemble(ident(), a, b, AssembleOptions{NominalWindow: 60 * time.Second})
	m := snap.Metrics
	if m.DeviceReadBytes.Availability != "partial" || m.DeviceReadBytes.Quality != "proxy" || !strings.Contains(m.DeviceReadBytes.Reason, "OST") || *m.DeviceReadBytes.Value != 600 || *m.DeviceWriteBytes.Value != 1200 || m.DeviceWriteBytes.Availability != "partial" {
		t.Fatalf("device = %+v %+v", m.DeviceReadBytes, m.DeviceWriteBytes)
	}
	if m.ReadIOPS.Availability != "available" || *m.ReadIOPS.Value != 1 || *m.WriteIOPS.Value != 2 {
		t.Fatalf("iops = %+v %+v", m.ReadIOPS, m.WriteIOPS)
	}
	if m.TierTotalBytes.Availability != "available" {
		t.Fatalf("block-backed statvfs is per volume: %+v", m.TierTotalBytes)
	}
}

// TestAssembleZeroEventsIsAvailableNotMissing은 0건 관측의 가용성 표기를 검증한다.
func TestAssembleZeroEventsIsAvailableNotMissing(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a, b := obs(t0, 0, 1), obs(t0, 60, 1)
	a.Agent.Mounts[1].Events = map[string]int64{}
	b.Agent.Mounts[1].Events = map[string]int64{}
	snap := Assemble(ident(), a, b, AssembleOptions{NominalWindow: 60 * time.Second})
	if ev := snap.Volumes[1].IOEvents; ev.Availability == "unavailable" {
		t.Fatalf("watcher with zero events must not be unavailable: %+v", ev)
	}
}

// TestAgentCountersJSONRoundTrip은 에이전트 카운터의 JSON 왕복을 검증한다.
func TestAgentCountersJSONRoundTrip(t *testing.T) {
	// 사이드카는 에이전트 응답을 JSON으로 받으므로 직렬화 후에도 같은 결과가 나와야 한다.
	t0 := time.Unix(1000, 0)
	a, b := obs(t0, 0, 1), obs(t0, 60, 3)
	for _, o := range []*Observation{&a, &b} {
		raw, err := json.Marshal(o.Agent)
		if err != nil {
			t.Fatal(err)
		}
		var back AgentCounters
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"buckets"`) {
			t.Fatalf("hist json keys: %s", raw)
		}
		o.Agent = &back
	}
	snap := Assemble(ident(), a, b, AssembleOptions{NominalWindow: 60 * time.Second})
	if v := *snap.NodeMetrics.Metrics["io_latency_p95_ms"].Value; v != 0.199 {
		t.Fatalf("p95 after json = %v", v)
	}
	if v := *snap.Volumes[0].Metrics["app_read_bytes"].Value; v != 1400 {
		t.Fatalf("vol bytes after json = %v", v)
	}
}

// 환경 특정 사유(예: 4.80 단일 sda)는 코드에 고정하지 않고 환경 프로필(env)로 주입한다 — 미설정이면 일반 사유.
// TestAssembleUsesEnvProfileReasons는 환경 프로필의 측정 불가 사유를 검증한다.
func TestAssembleUsesEnvProfileReasons(t *testing.T) {
	t0 := time.Unix(1000, 0)
	prof := ProfileFromEnv(func(k string) string {
		return map[string]string{EnvReasonCalibration: "4.80: sda 단일 디스크", EnvReasonTopology: "4.80: 노드·랙 없음"}[k]
	})
	snap := Assemble(ident(), obs(t0, 0, 1), obs(t0, 60, 3), AssembleOptions{NominalWindow: 60 * time.Second, Profile: prof})
	if snap.Metrics.MaxIOPS.Reason != "4.80: sda 단일 디스크" || snap.Connection.RackID.Reason != "4.80: 노드·랙 없음" {
		t.Fatalf("profile reasons not applied: %q %q", snap.Metrics.MaxIOPS.Reason, snap.Connection.RackID.Reason)
	}
	for _, r := range []string{DefaultCalibrationReason, DefaultTopologyReason, ReasonNFSExportStatvfs, lustreReason([]string{"nfs4"}), lustreReason([]string{"lustre"})} {
		if strings.Contains(r, "4.80") || strings.Contains(r, "sda") || strings.Contains(r, "단일") {
			t.Fatalf("default reason must not assert a specific environment: %q", r)
		}
	}
	if !strings.Contains(lustreReason([]string{"lustre"}), "미구현") {
		t.Fatalf("lustre volume reason = %q", lustreReason([]string{"lustre"}))
	}
}

// 누적 카운터가 구간 중 줄었으면(fanotify 감시 재시작·노드 에이전트 재시작) 0으로 조용히 깎지 않고 미측정 + 사유로 둔다(리뷰 #15).
// TestAssembleCounterResetIsUnavailable은 카운터 초기화 시 가용성 표기를 검증한다.
func TestAssembleCounterResetIsUnavailable(t *testing.T) {
	t0 := time.Unix(1000, 0)
	snap := Assemble(ident(), obs(t0, 0, 3), obs(t0, 60, 1), AssembleOptions{NominalWindow: 60 * time.Second})
	v := snap.Volumes[0]
	if v.IOEvents == nil || v.IOEvents.Availability != "unavailable" || !strings.Contains(v.IOEvents.Reason, "재시작") {
		t.Fatalf("events after reset = %+v", v.IOEvents)
	}
	if m := v.Metrics["app_read_bytes"]; m.Availability != "unavailable" || !strings.Contains(m.Reason, "재시작") {
		t.Fatalf("bytes after reset = %+v", m)
	}
}
