// Package ioobserve는 워크로드 관측값을 출처와 가용성 정보가 있는 스냅샷으로 조립한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package ioobserve

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/gluesysredis"
	"ai-storage-orchestrator/pkg/types"
)

// Identity는 웹훅·downward API가 준 파드 연결 정보다.
type Identity struct {
	TraceID, ContextID       string
	Namespace, PodName, Node string
	PodUID                   string
	WorkflowUID, StageID     string
	JobName                  string
	Volumes                  []VolumeSpec
}

// AssembleOptions는 구간 해석 옵션이다.
type AssembleOptions struct {
	// NominalWindow는 설정된 수집 주기다. 실제 구간이 2배를 넘으면 stale로 표시한다.
	NominalWindow time.Duration
	// Seq는 snapshot_id 일련번호다.
	Seq int
	// PeakVolumeBytes는 구간 중 샘플링한 볼륨 저장 바이트 합의 최대값이다(없으면 종료 시점 값).
	PeakVolumeBytes *float64
	// Profile은 환경별 측정 불가 사유(미설정이면 일반 사유)다.
	Profile EnvProfile
	// Gluesys는 글루시스 Redis 에서 읽은 값이다(연동이 꺼져 있으면 nil → 출력이 달라지지 않는다).
	Gluesys *gluesysredis.Reading
	// TierMax는 KETI 가 측정해 설정으로 넣은 티어 성능 상한이다(비면 출력이 달라지지 않는다).
	TierMax TierMaxConfig
}

func f64(v float64) *float64 { return &v }

func measured(v float64, source, scope string) *types.MetricSample {
	return &types.MetricSample{Value: f64(v), Availability: "available", Quality: "measured", Source: source, Scope: scope}
}

func proxy(v float64, source, scope, reason string) *types.MetricSample {
	return &types.MetricSample{Value: f64(v), Availability: "partial", Quality: "proxy", Source: source, Scope: scope, Reason: reason}
}

func unavailable(source, scope, reason string) *types.MetricSample {
	if source == "" {
		source = "none"
	}
	return &types.MetricSample{Availability: "unavailable", Quality: "missing", Source: source, Scope: scope, Reason: reason}
}

func textUnavailable(reason string) *types.TextSample {
	return &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "none", Reason: reason}
}

// agentReason은 에이전트 관측이 없을 때의 사유다.
func agentReason(o Observation) string {
	if o.AgentReason != "" {
		return o.AgentReason
	}
	return "노드 에이전트(io-observer node) 미응답으로 커널 카운터 없음"
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func mountByPath(a *AgentCounters, path string) *MountCounters {
	if a == nil {
		return nil
	}
	for i := range a.Mounts {
		if a.Mounts[i].Path == path {
			return &a.Mounts[i]
		}
	}
	return nil
}

func scanByPath(o Observation, path string) *VolumeScan {
	for i := range o.Scans {
		if o.Scans[i].MountPath == path {
			return &o.Scans[i]
		}
	}
	return nil
}

func isNFS(fs string) bool { return strings.HasPrefix(fs, "nfs") }

// Assemble은 두 시점 관측의 delta로 StorageSnapshotV1(v2.9 확장)을 만든다.
// 측정 불가 항목은 값 없이 기능적 사유를 남기고, proxy 값은 partial로 낮춘다.
func Assemble(id Identity, before, after Observation, opt AssembleOptions) *types.StorageSnapshotV1 {
	window := after.At.Sub(before.At)
	sec := window.Seconds()
	snap := &types.StorageSnapshotV1{
		APIVersion: types.StorageSnapshotAPIVersionV1, Revision: 1,
		SnapshotID: fmt.Sprintf("%s-%s-%d", firstNonEmpty(id.TraceID, "notrace"), id.PodUID, opt.Seq),
		Pod:        id.Namespace + "/" + id.PodName, Node: id.Node, TraceID: id.TraceID, ContextID: id.ContextID,
		CollectedAt: after.At.UTC(), WindowSeconds: sec,
	}
	if len(id.Volumes) > 0 {
		snap.PVC = id.Volumes[0].PVC
	}
	m := &snap.Metrics
	ag := after.Agent != nil && before.Agent != nil

	// --- 파드 단위 앱 바이트·증폭률(/proc/<pid>/io, 사이드카 공유 PID 네임스페이스) ---
	var pio *ProcIO
	if before.ProcIO != nil && after.ProcIO != nil {
		d := after.ProcIO.Sub(*before.ProcIO)
		pio = &d
		src := "/proc/<pid>/io (파드 내 워크로드 프로세스 합, 소켓·파이프 포함)"
		m.AppReadBytes = measured(float64(d.RChar), src+" rchar", "pod")
		m.AppWriteBytes = measured(float64(d.WChar), src+" wchar", "pod")
		m.PagecacheMissReadBytes = measured(float64(d.ReadBytes), "/proc/<pid>/io read_bytes (스토리지 계층에서 가져온 바이트, NFS는 클라이언트 페이지캐시 미스)", "pod")
		m.DirtiedWriteBytes = measured(float64(d.WriteBytes), "/proc/<pid>/io write_bytes (더티로 만든 바이트, 블록 디바이스 바이트 아님)", "pod")
		if v, ok := RWAmplification(d); ok {
			m.RWAmplification = *proxy(v, "/proc/<pid>/io (read_bytes+write_bytes-cancelled_write_bytes)/(rchar+wchar)", "pod", "분자는 프로세스 스토리지 계층 바이트이며 규격의 OST device_read_bytes·device_write_bytes가 아님")
		} else {
			m.RWAmplification = *unavailable("/proc/<pid>/io", "pod", "구간 내 워크로드의 읽기·쓰기 요청이 없어 증폭률 분모 0")
		}
		if d.RChar > 0 {
			m.CacheHitRatio = *proxy(clamp01(1-float64(d.ReadBytes)/float64(d.RChar)), "1-(read_bytes/rchar), 페이지 캐시만", "pod", ReasonNoStorageCache)
		} else {
			m.CacheHitRatio = *unavailable("/proc/<pid>/io", "pod", ReasonNoStorageCache+"; 구간 내 읽기 없음")
		}
		if sec > 0 {
			m.ReadThroughputBPS = *measured(float64(d.ReadBytes)/sec, "/proc/<pid>/io Δread_bytes/구간 (스토리지 계층 전달량)", "pod")
			m.WriteThroughputBPS = *measured(float64(d.WriteBytes)/sec, "/proc/<pid>/io Δwrite_bytes/구간", "pod")
		}
	} else {
		r := firstNonEmpty(after.ProcReason, before.ProcReason, "공유 PID 네임스페이스에서 워크로드 /proc/<pid>/io를 읽지 못함")
		m.AppReadBytes = unavailable("/proc/<pid>/io", "pod", r)
		m.AppWriteBytes = unavailable("/proc/<pid>/io", "pod", r)
		m.PagecacheMissReadBytes = unavailable("/proc/<pid>/io", "pod", r)
		m.DirtiedWriteBytes = unavailable("/proc/<pid>/io", "pod", r)
		m.RWAmplification = *unavailable("/proc/<pid>/io", "pod", r)
		m.CacheHitRatio = *unavailable("/proc/<pid>/io", "pod", r)
		m.ReadThroughputBPS = *unavailable("/proc/<pid>/io", "pod", r)
		m.WriteThroughputBPS = *unavailable("/proc/<pid>/io", "pod", r)
	}

	// --- 네트워크 ---
	if before.Net != nil && after.Net != nil {
		rx := subU(after.Net.RxBytes, before.Net.RxBytes)
		tx := subU(after.Net.TxBytes, before.Net.TxBytes)
		m.NetworkTransferBytes = measured(float64(rx+tx), "/proc/<pid>/net/dev 파드 네트워크 네임스페이스 rx+tx (lo 제외)", "pod")
	} else {
		m.NetworkTransferBytes = unavailable("/proc/<pid>/net/dev", "pod", firstNonEmpty(after.NetReason, "파드 네트워크 네임스페이스 카운터를 읽지 못함"))
	}

	// --- 마운트 유형 판정(NFS 여부) ---
	anyNFS, allKnown := false, ag
	if ag {
		for _, v := range id.Volumes {
			mc := mountByPath(after.Agent, v.MountPath)
			if mc == nil {
				allKnown = false
				continue
			}
			if isNFS(mc.FSType) {
				anyNFS = true
			}
		}
	}

	// --- cgroup io.stat / io.pressure (에이전트) ---
	if ag && before.Agent.IOStat != nil && after.Agent.IOStat != nil {
		rb := float64(subU(after.Agent.IOStat.RBytes, before.Agent.IOStat.RBytes))
		wb := float64(subU(after.Agent.IOStat.WBytes, before.Agent.IOStat.WBytes))
		ri := float64(subU(after.Agent.IOStat.RIOs, before.Agent.IOStat.RIOs))
		wi := float64(subU(after.Agent.IOStat.WIOs, before.Agent.IOStat.WIOs))
		src := "cgroup v2 io.stat (파드 cgroup, 로컬 블록 디바이스)"
		if anyNFS || !allKnown {
			reason := ReasonNFSBlockNotCharged
			if !anyNFS {
				reason = "볼륨 마운트 유형을 확인하지 못해 블록 I/O 귀속 범위 불명"
			}
			m.DeviceReadBytes = proxy(rb, src+" rbytes", "pod", reason)
			m.DeviceWriteBytes = proxy(wb, src+" wbytes", "pod", reason)
			if sec > 0 {
				m.ReadIOPS = *proxy(ri/sec, src+" rios/구간", "pod", reason)
				m.WriteIOPS = *proxy(wi/sec, src+" wios/구간", "pod", reason)
			}
		} else {
			m.DeviceReadBytes = proxy(rb, src+" rbytes", "pod", "규격의 OST device_read_bytes가 아닌 로컬 블록 디바이스 카운터")
			m.DeviceWriteBytes = proxy(wb, src+" wbytes", "pod", "규격의 OST device_write_bytes가 아닌 로컬 블록 디바이스 카운터")
			if sec > 0 {
				m.ReadIOPS = *measured(ri/sec, src+" rios/구간", "pod")
				m.WriteIOPS = *measured(wi/sec, src+" wios/구간", "pod")
			}
		}
	} else {
		r := agentReason(after)
		if ag {
			r = firstNonEmpty(after.Agent.CgroupReason, "파드 cgroup io.stat 미가용(cgroup v2 io 컨트롤러 없음)")
		}
		m.DeviceReadBytes = unavailable("cgroup io.stat", "pod", r)
		m.DeviceWriteBytes = unavailable("cgroup io.stat", "pod", r)
		m.ReadIOPS = *unavailable("cgroup io.stat", "pod", r)
		m.WriteIOPS = *unavailable("cgroup io.stat", "pod", r)
	}
	if m.ReadIOPS.Availability != "unavailable" && m.WriteIOPS.Availability != "unavailable" {
		ri, wi := *m.ReadIOPS.Value, *m.WriteIOPS.Value
		if wi > 0 {
			m.ReadWriteRatio = types.MetricSample{Value: f64(ri / wi), Availability: m.ReadIOPS.Availability, Quality: m.ReadIOPS.Quality, Source: "read_iops/write_iops", Scope: "pod", Reason: m.ReadIOPS.Reason}
		} else {
			m.ReadWriteRatio = *unavailable("read_iops/write_iops", "pod", "구간 내 쓰기 I/O 0건으로 비율 정의 불가")
		}
		if n := ri + wi; n > 0 && pio != nil && sec > 0 {
			m.AverageIOSizeBytes = types.MetricSample{Value: f64(float64(pio.ReadBytes+pio.WriteBytes) / sec / n), Availability: "partial", Quality: "proxy",
				Source: "(read_bytes+write_bytes)/(rios+wios)", Scope: "pod", Reason: "바이트(/proc io)와 I/O 건수(cgroup io.stat)의 계층이 달라 근사"}
		} else {
			m.AverageIOSizeBytes = *unavailable("io.stat", "pod", "구간 내 블록 I/O 건수 0")
		}
	} else {
		r := firstNonEmpty(m.ReadIOPS.Reason, "I/O 건수 미가용")
		m.ReadWriteRatio = *unavailable("io.stat", "pod", r)
		m.AverageIOSizeBytes = *unavailable("io.stat", "pod", r)
	}
	if ag && before.Agent.PressureSomeUS != nil && after.Agent.PressureSomeUS != nil {
		ms := float64(subU(*after.Agent.PressureSomeUS, *before.Agent.PressureSomeUS)) / 1000
		m.IOWaitMS = measured(ms, "cgroup v2 io.pressure some total (파드 cgroup, I/O 대기로 지연된 시간)", "pod")
		if sec > 0 {
			m.StorageWaitRatio = *measured(ms/(sec*1000), "io.pressure some Δtotal/구간", "pod")
		}
	} else {
		r := agentReason(after)
		if ag {
			r = firstNonEmpty(after.Agent.CgroupReason, "파드 cgroup io.pressure 미가용(PSI 비활성 또는 cgroup v1)")
		}
		m.IOWaitMS = unavailable("cgroup io.pressure", "pod", r)
		m.StorageWaitRatio = *unavailable("cgroup io.pressure", "pod", r)
	}

	// --- bpftrace cgroup 카운터 ---
	if ag && before.Agent.BPF != nil && after.Agent.BPF != nil {
		d := after.Agent.BPF.Sub(*before.Agent.BPF)
		src := "bpftrace tracepoint:syscalls (파드 cgroup)"
		m.ReaddirCount = measured(float64(d.Readdir), src+" getdents64", "pod")
		m.GetattrCount = measured(float64(d.Getattr), src+" statx/newfstatat/newstat/newlstat/newfstat", "pod")
		m.MetadataOps = *measured(float64(d.Readdir+d.Getattr), src+" readdir+getattr", "pod")
		if v, ok := d.FsyncAvgMS(); ok {
			m.FsyncAvgLatencyMS = measured(v, src+" sys_enter/exit_fsync·fdatasync 평균", "pod")
			m.FsyncLatencyMS = *measured(v, src+" fsync 평균 지연", "pod")
		} else {
			m.FsyncAvgLatencyMS = unavailable(src, "pod", "구간 내 fsync/fdatasync 호출 없음")
			m.FsyncLatencyMS = *unavailable(src, "pod", "구간 내 fsync/fdatasync 호출 없음")
		}
		if after.Agent.KFuncReason != "" {
			m.RandomReadRatio = unavailable("bpftrace kfunc vfs_read", "pod", after.Agent.KFuncReason)
		} else if v, ok := d.RandomReadRatio(); ok {
			m.RandomReadRatio = measured(v, "bpftrace kfunc vfs_read 오프셋 연속성(같은 file 직전 읽기 끝≠시작이면 랜덤)", "pod")
		} else {
			m.RandomReadRatio = unavailable("bpftrace kfunc vfs_read", "pod", "구간 내 판정 가능한 연속 읽기 없음")
		}
	} else {
		r := agentReason(after)
		if ag {
			r = firstNonEmpty(after.Agent.BPFReason, "eBPF 추적 미가용")
		}
		m.ReaddirCount = unavailable("bpftrace", "pod", r)
		m.GetattrCount = unavailable("bpftrace", "pod", r)
		m.MetadataOps = *unavailable("bpftrace", "pod", r)
		m.FsyncAvgLatencyMS = unavailable("bpftrace", "pod", r)
		m.FsyncLatencyMS = *unavailable("bpftrace", "pod", r)
		m.RandomReadRatio = unavailable("bpftrace", "pod", r)
	}

	// --- 파드 귀속 불가·폐기 지표 ---
	m.QueueDepth = *unavailable("/sys/block/<dev>/stat", "pod", ReasonBlockNotAttributable)
	m.AvgIOLatencyMS = unavailable("/sys/block/<dev>/stat", "pod", ReasonBlockNotAttributable)
	m.IOLatencyP95MS = unavailable("bpftrace block_rq", "pod", ReasonBlockNotAttributable)
	m.RereadDiscardRatio = *unavailable("none", "pod", ReasonNoReread)
	m.DecompressionExpansionRatio = *unavailable("none", "pod", ReasonNoDecompression)
	m.MaxIOPS = unavailable("none", "node", opt.Profile.calibration())
	m.MaxThroughputBytesPerSec = unavailable("none", "node", opt.Profile.calibration())

	// --- 볼륨 스캔·용량 ---
	var smallN, filesN int64
	var totBefore, totAfter float64
	scanOK := false
	var statTotal, statAvail *uint64
	statReason := ""
	for _, v := range id.Volumes {
		sa, sb := scanByPath(after, v.MountPath), scanByPath(before, v.MountPath)
		if sa != nil && sa.Scan != nil {
			scanOK = true
			smallN += sa.Scan.Buckets["lt_4k"] + sa.Scan.Buckets["4k_64k"]
			filesN += sa.Scan.Files
			totAfter += float64(sa.Scan.TotalBytes)
		}
		if sb != nil && sb.Scan != nil {
			totBefore += float64(sb.Scan.TotalBytes)
		}
		if sa != nil && sa.TotalBytes != nil && statTotal == nil {
			statTotal, statAvail = sa.TotalBytes, sa.AvailBytes
		} else if sa != nil && sa.StatfsReason != "" {
			statReason = sa.StatfsReason
		}
	}
	if scanOK && filesN > 0 {
		m.SmallFileRatio = *measured(float64(smallN)/float64(filesN), "볼륨 파일시스템 스캔: 64KiB 미만 파일 비율", "pod")
	} else if scanOK {
		m.SmallFileRatio = *unavailable("볼륨 파일시스템 스캔", "pod", "마운트된 볼륨에 파일 없음")
	} else {
		m.SmallFileRatio = *unavailable("볼륨 파일시스템 스캔", "pod", firstNonEmpty(firstScanReason(after), "마운트된 PVC 볼륨 없음"))
	}
	if scanOK {
		peak := totAfter
		if opt.PeakVolumeBytes != nil && *opt.PeakVolumeBytes > peak {
			peak = *opt.PeakVolumeBytes
		}
		growth := peak - totBefore
		if growth < 0 {
			growth = 0
		}
		m.TempSpacePeakBytes = *measured(growth, "볼륨 파일시스템 스캔: 구간 시작 대비 저장 바이트 최대 증가분", "pod")
		m.VolumeUsedBytes = measured(totAfter, "볼륨 파일시스템 스캔: 파일 바이트 합", "pod")
	} else {
		r := firstNonEmpty(firstScanReason(after), "마운트된 PVC 볼륨 없음")
		m.TempSpacePeakBytes = *unavailable("볼륨 파일시스템 스캔", "pod", r)
		m.VolumeUsedBytes = unavailable("볼륨 파일시스템 스캔", "pod", r)
	}
	if statTotal != nil {
		src := "statvfs(볼륨 마운트)"
		if anyNFS {
			m.TierTotalBytes = proxy(float64(*statTotal), src+" f_blocks", "volume", ReasonNFSExportStatvfs)
			m.TierUsedBytes = proxy(float64(*statTotal-minU(*statAvail, *statTotal)), src+" f_blocks-f_bavail", "volume", ReasonNFSExportStatvfs)
			m.VolumeAvailableBytes = proxy(float64(*statAvail), src+" f_bavail", "volume", ReasonNFSExportStatvfs)
		} else {
			m.TierTotalBytes = measured(float64(*statTotal), src+" f_blocks", "volume")
			m.TierUsedBytes = measured(float64(*statTotal-minU(*statAvail, *statTotal)), src+" f_blocks-f_bavail", "volume")
			m.VolumeAvailableBytes = measured(float64(*statAvail), src+" f_bavail", "volume")
		}
	} else {
		r := firstNonEmpty(statReason, "마운트된 PVC 볼륨 없음")
		m.TierTotalBytes = unavailable("statvfs", "volume", r)
		m.TierUsedBytes = unavailable("statvfs", "volume", r)
		m.VolumeAvailableBytes = unavailable("statvfs", "volume", r)
	}

	// --- 볼륨별 분리 지표 ---
	conn := &types.SnapshotConnection{Namespace: id.Namespace, PodUID: id.PodUID, WorkflowUID: id.WorkflowUID, StageID: id.StageID, JobName: id.JobName,
		StorageNodeID: textUnavailable(opt.Profile.topology()), RackID: textUnavailable(opt.Profile.topology()),
		LustreJobID: textUnavailable(lustreReason(volumeFSTypes(after))), FID: textUnavailable(lustreReason(volumeFSTypes(after)))}
	for _, v := range id.Volumes {
		conn.Volumes = append(conn.Volumes, types.VolumeRef{PVC: v.PVC, MountPath: v.MountPath})
		snap.Volumes = append(snap.Volumes, volumeMetrics(v, before, after, ag))
	}
	snap.Connection = conn

	// --- 노드 디바이스 ---
	snap.NodeMetrics = nodeMetrics(id, before, after, ag, sec, opt.Profile)

	// --- 수집 상태 ---
	switch {
	case opt.NominalWindow > 0 && window > 2*opt.NominalWindow:
		snap.CollectionStatus = "stale"
	case pio != nil && ag:
		snap.CollectionStatus = "ok"
	default:
		snap.CollectionStatus = "partial"
	}

	// --- 글루시스 Redis 값 반영(연동 off = nil 이면 무연산) ---
	applyGluesys(snap, opt.Gluesys)
	// --- 티어 성능 상한(KETI 설정값, 설정이 없으면 무연산) ---
	gluesysTier := ""
	if opt.Gluesys != nil && opt.Gluesys.StorageTier.OK {
		gluesysTier = opt.Gluesys.StorageTier.Value
	}
	applyTierMax(snap, opt.TierMax, gluesysTier)
	return snap
}

func firstScanReason(o Observation) string {
	for _, s := range o.Scans {
		if s.ScanReason != "" {
			return s.ScanReason
		}
	}
	return ""
}

func minU(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func volumeMetrics(v VolumeSpec, before, after Observation, ag bool) types.VolumeMetrics {
	vm := types.VolumeMetrics{PVC: v.PVC, MountPath: v.MountPath, Metrics: map[string]types.MetricSample{}}
	var ma, mb *MountCounters
	if ag {
		ma, mb = mountByPath(after.Agent, v.MountPath), mountByPath(before.Agent, v.MountPath)
	}
	reason := agentReason(after)
	if ag && ma == nil {
		reason = "컨테이너 mountinfo에서 볼륨 마운트를 찾지 못함"
	}
	if ma != nil && mb != nil && ma.ReadBytes != nil && mb.ReadBytes != nil && ma.WriteBytes != nil && mb.WriteBytes != nil &&
		(*ma.ReadBytes < *mb.ReadBytes || *ma.WriteBytes < *mb.WriteBytes) {
		vm.Metrics["app_read_bytes"] = *unavailable("bpftrace vfs_read", "volume", ReasonCounterReset)
		vm.Metrics["app_write_bytes"] = *unavailable("bpftrace vfs_write", "volume", ReasonCounterReset)
	} else if ma != nil && mb != nil && ma.ReadBytes != nil && mb.ReadBytes != nil && ma.WriteBytes != nil && mb.WriteBytes != nil {
		src := "bpftrace kretfunc vfs_read/vfs_write (cgroup×mnt_id, 볼륨 마운트 단위 요청 바이트, 출력 주기 단위 반영)"
		vm.Metrics["app_read_bytes"] = *measured(float64(subU(*ma.ReadBytes, *mb.ReadBytes)), src, "volume")
		vm.Metrics["app_write_bytes"] = *measured(float64(subU(*ma.WriteBytes, *mb.WriteBytes)), src, "volume")
	} else {
		r := reason
		if ma != nil && ma.BytesReason != "" {
			r = ma.BytesReason
		}
		vm.Metrics["app_read_bytes"] = *unavailable("bpftrace vfs_read", "volume", r)
		vm.Metrics["app_write_bytes"] = *unavailable("bpftrace vfs_write", "volume", r)
	}
	reset := false
	if ma != nil && mb != nil {
		for k, val := range ma.Events {
			if val < mb.Events[k] {
				reset = true
			}
		}
	}
	if reset {
		vm.IOEvents = &types.EventSample{Availability: "unavailable", Source: "fanotify", Reason: ReasonCounterReset}
		vm.Metrics["readdir_count"] = *unavailable("fanotify", "volume", ReasonCounterReset)
	} else if ma != nil && mb != nil && ma.Events != nil && mb.Events != nil {
		counts := map[string]int64{}
		for k, val := range ma.Events {
			counts[k] = val - mb.Events[k]
		}
		vm.IOEvents = &types.EventSample{Availability: "partial", Source: "fanotify FAN_MARK_MOUNT(컨테이너 볼륨 마운트)", Reason: ReasonFanotifyLowerBound + "; Lustre changelog 미연동", LowerBound: true, Counts: counts}
		vm.Metrics["readdir_count"] = *proxy(float64(counts["readdir"]), "fanotify 디렉터리 FAN_ACCESS", "volume", ReasonFanotifyLowerBound)
	} else {
		r := reason
		if ma != nil && ma.EventReason != "" {
			r = ma.EventReason
		}
		vm.IOEvents = &types.EventSample{Availability: "unavailable", Source: "fanotify", Reason: r}
		vm.Metrics["readdir_count"] = *unavailable("fanotify", "volume", r)
	}
	vm.Metrics["getattr_count"] = *unavailable("none", "volume", ReasonNoGetattrEvent)
	if s := scanByPath(after, v.MountPath); s != nil && s.Scan != nil {
		b := map[string]int64{}
		for k, val := range s.Scan.Buckets {
			b[k] = val
		}
		vm.FileCountBySizeBucket = &types.BucketSample{Availability: "available", Source: "볼륨 파일시스템 스캔(정규 파일 크기)", Buckets: b}
		vm.Metrics["volume_used_bytes"] = *measured(float64(s.Scan.TotalBytes), "볼륨 파일시스템 스캔: 파일 바이트 합", "volume")
	} else {
		r := "볼륨 스캔 결과 없음"
		if s != nil && s.ScanReason != "" {
			r = s.ScanReason
		}
		vm.FileCountBySizeBucket = &types.BucketSample{Availability: "unavailable", Source: "볼륨 파일시스템 스캔", Reason: r}
	}
	return vm
}

func nodeMetrics(id Identity, before, after Observation, ag bool, sec float64, profile EnvProfile) *types.NodeMetrics {
	nm := &types.NodeMetrics{Node: id.Node, Metrics: map[string]types.MetricSample{}}
	names := []string{"read_iops", "write_iops", "read_throughput_bytes_per_sec", "write_throughput_bytes_per_sec", "device_read_bytes", "device_write_bytes", "avg_io_latency_ms", "io_latency_p95_ms", "queue_depth", "util_ratio"}
	fill := func(reason string) {
		for _, n := range names {
			nm.Metrics[n] = *unavailable("/sys/block/<dev>/stat", "node", reason)
		}
	}
	nm.Metrics["max_iops"] = *unavailable("none", "node", profile.calibration())
	nm.Metrics["max_throughput_bytes_per_sec"] = *unavailable("none", "node", profile.calibration())
	if !ag {
		fill(agentReason(after))
		return nm
	}
	// 파드 볼륨을 담는 디바이스(에이전트가 판정)를 고른다.
	dev, reason := "", ""
	for _, v := range id.Volumes {
		if mc := mountByPath(after.Agent, v.MountPath); mc != nil {
			if mc.Device != "" && dev == "" {
				dev = mc.Device
			} else if mc.DeviceReason != "" {
				reason = mc.DeviceReason
			}
		}
	}
	if dev == "" {
		fill(firstNonEmpty(reason, "파드 볼륨을 담는 로컬 블록 디바이스를 판정하지 못함"))
		return nm
	}
	var da, db *BlockDevice
	for i := range after.Agent.Devices {
		if after.Agent.Devices[i].Name == dev {
			da = &after.Agent.Devices[i]
		}
	}
	for i := range before.Agent.Devices {
		if before.Agent.Devices[i].Name == dev {
			db = &before.Agent.Devices[i]
		}
	}
	if da == nil || db == nil || sec <= 0 {
		fill("디바이스 " + dev + " 카운터 없음")
		return nm
	}
	nm.Device, nm.Rotational = dev, da.Rotational
	bm := BlockDelta(db.Stat, da.Stat, time.Duration(sec*float64(time.Second)))
	src := "/sys/block/" + dev + "/stat Δ"
	nm.Metrics["read_iops"] = *measured(bm.ReadIOPS, src+"reads/구간", "node")
	nm.Metrics["write_iops"] = *measured(bm.WriteIOPS, src+"writes/구간", "node")
	nm.Metrics["read_throughput_bytes_per_sec"] = *measured(bm.ReadBps, src+"read_sectors×512/구간", "node")
	nm.Metrics["write_throughput_bytes_per_sec"] = *measured(bm.WriteBps, src+"write_sectors×512/구간", "node")
	nm.Metrics["device_read_bytes"] = *measured(bm.ReadBytes, src+"read_sectors×512", "node")
	nm.Metrics["device_write_bytes"] = *measured(bm.WriteBytes, src+"write_sectors×512", "node")
	nm.Metrics["queue_depth"] = *measured(bm.AvgQueueDepth, src+"time_in_queue/구간(평균 대기열 깊이)", "node")
	nm.Metrics["util_ratio"] = *measured(bm.UtilRatio, src+"io_ticks/구간", "node")
	if bm.LatencyAvailable {
		nm.Metrics["avg_io_latency_ms"] = *measured(bm.AvgLatencyMS, src+"(read_ticks+write_ticks)/완료건수", "node")
	} else {
		nm.Metrics["avg_io_latency_ms"] = *unavailable(src, "node", "구간 내 완료된 블록 I/O 없음")
	}
	if da.HistReason != "" {
		nm.Metrics["io_latency_p95_ms"] = *unavailable("bpftrace block_rq_issue/complete", "node", da.HistReason)
	} else if p, lower, ok := da.LatencyUS.Sub(db.LatencyUS).PercentileBound(0.95); ok && lower {
		nm.Metrics["io_latency_p95_ms"] = *proxy(p/1000, "bpftrace block_rq_issue→complete lhist(100µs 버킷, 상한 초과 버킷)", "node",
			"p95가 히스토그램 상한 초과 버킷에 속해 하한값만 알 수 있음")
	} else if ok {
		nm.Metrics["io_latency_p95_ms"] = *measured(p/1000, "bpftrace block_rq_issue→complete lhist(100µs 버킷 상한)", "node")
	} else {
		nm.Metrics["io_latency_p95_ms"] = *unavailable("bpftrace block_rq", "node", "구간 내 완료된 블록 I/O 없음")
	}
	return nm
}

// allSamples는 스냅샷의 모든 MetricSample을 이름과 함께 모은다(검증·상태 판정용).
func allSamples(s *types.StorageSnapshotV1) map[string]types.MetricSample {
	out := map[string]types.MetricSample{}
	v := reflect.ValueOf(s.Metrics)
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		switch f := v.Field(i).Interface().(type) {
		case types.MetricSample:
			out["metrics."+name] = f
		case *types.MetricSample:
			if f != nil {
				out["metrics."+name] = *f
			}
		}
	}
	for _, vol := range s.Volumes {
		for k, ms := range vol.Metrics {
			out["volumes."+vol.PVC+"."+k] = ms
		}
	}
	if s.NodeMetrics != nil {
		for k, ms := range s.NodeMetrics.Metrics {
			out["node."+k] = ms
		}
	}
	return out
}

// volumeFSTypes는 노드 에이전트가 본 볼륨 마운트의 파일시스템 유형들이다.
func volumeFSTypes(o Observation) []string {
	var out []string
	if o.Agent != nil {
		for _, m := range o.Agent.Mounts {
			out = append(out, m.FSType)
		}
	}
	return out
}
