package ioobserve

// 글루시스 Redis 스토리지 Metric 을 스냅샷 칸에 넣는다(설계: docs/gluesys_redis_metric_mapping_v1.md).
//
// 규칙:
//   - 연동이 꺼져 있거나(Reading nil) 칸이 실패하면 **기존 값을 그대로 둔다**. 출력이 달라지지 않는다.
//   - 우리 측정값이 있는 칸(random_read_ratio, metadata 계열, fsync, storage_wait_ratio 등)은 바꾸지 않는다.
//   - queue_depth 는 손대지 않는다(내부 결정 대기).
//   - 스키마(metric/v1)는 바꾸지 않는다. 계약에 칸이 없는 값은 metric_map(volumes[].metrics,
//     node_metrics.metrics)과 connection.volumes[](volume_ref)에 넣는다.

import (
	"fmt"
	"strings"

	"ai-storage-orchestrator/pkg/gluesysredis"
	"ai-storage-orchestrator/pkg/types"
)

// gluesysSample은 Field 를 계약의 MetricSample 로 바꾼다. 값이 없으면 nil(기존 값 유지)이다.
func gluesysSample(f gluesysredis.Field, source, scope string) *types.MetricSample {
	if !f.OK {
		return nil
	}
	s := &types.MetricSample{Value: f64(f.Value), Source: source, Scope: scope, Stale: f.Stale, Reason: f.Reason}
	if f.Baseline {
		// 기준값 구간은 I/O 가 빠져 있다 → partial/proxy(계약상 reason 필수).
		s.Availability, s.Quality = "partial", "proxy"
		if s.Reason == "" {
			s.Reason = gluesysredis.ReasonBaseline
		}
		return s
	}
	s.Availability, s.Quality = "available", "measured"
	return s
}

// gluesysEstimated는 추정값(재개방 비율)을 계약 표기로 바꾼다.
func gluesysEstimated(f gluesysredis.Field, source, scope string) *types.MetricSample {
	if !f.OK {
		return nil
	}
	return &types.MetricSample{Value: f64(f.Value), Availability: "available", Quality: "estimated",
		Source: source, Scope: scope, Stale: f.Stale, Reason: f.Reason}
}

func gluesysText(t gluesysredis.TextField, source string) *types.TextSample {
	if !t.OK {
		return nil
	}
	return &types.TextSample{Value: t.Value, Availability: "available", Quality: "measured",
		Source: source, Stale: t.Stale, Reason: t.Reason}
}

// applyGluesys는 Reading 을 스냅샷에 반영한다. g 가 nil 이면 아무것도 하지 않는다.
func applyGluesys(snap *types.StorageSnapshotV1, g *gluesysredis.Reading) {
	if snap == nil || g == nil {
		return
	}
	m := &snap.Metrics

	// 1) device 바이트 — 전체 키 합(티어별 값은 더하지 않는다).
	if s := gluesysSample(g.DeviceReadBytes, gluesysredis.SourceJobStats+" device_read_bytes(작업 전체 키 구간 합)", "pod"); s != nil {
		m.DeviceReadBytes = s
	}
	if s := gluesysSample(g.DeviceWriteBytes, gluesysredis.SourceJobStats+" device_write_bytes(작업 전체 키 구간 합)", "pod"); s != nil {
		m.DeviceWriteBytes = s
	}

	// 2) rw_amplification — 글루시스 device 바이트가 온전할 때만 measured 로 바꾼다.
	//    분모는 /proc/<pid>/io 의 rchar+wchar(= app_read_bytes + app_write_bytes).
	if g.DeviceReadBytes.OK && g.DeviceWriteBytes.OK && !g.DeviceReadBytes.Baseline && !g.DeviceWriteBytes.Baseline &&
		m.AppReadBytes != nil && m.AppReadBytes.Value != nil && m.AppWriteBytes != nil && m.AppWriteBytes.Value != nil {
		den := *m.AppReadBytes.Value + *m.AppWriteBytes.Value
		if den > 0 {
			m.RWAmplification = types.MetricSample{
				Value: f64((g.DeviceReadBytes.Value + g.DeviceWriteBytes.Value) / den), Availability: "available", Quality: "measured",
				Source: gluesysredis.SourceJobStats + " (device_read+device_write) / /proc/<pid>/io (rchar+wchar)", Scope: "pod",
				Stale: g.DeviceReadBytes.Stale || g.DeviceWriteBytes.Stale,
			}
		}
	}

	// 3) avg_io_latency_ms — OSS 서버 처리 시간임을 사유에 남긴다.
	if s := gluesysSample(g.AvgIOLatencyMS, gluesysredis.SourceJobStats+" avg_io_latency_ms", "pod"); s != nil {
		if !strings.Contains(s.Reason, gluesysredis.ReasonLatencyOSS) {
			s.Reason = strings.TrimSpace(gluesysredis.ReasonLatencyOSS + "; " + s.Reason)
		}
		m.AvgIOLatencyMS = s
	}

	// 4) reread_discard_ratio — io_events 기반 추정.
	if s := gluesysEstimated(g.RereadDiscardRatio, gluesysredis.SourceIOEvents, "pod"); s != nil {
		m.RereadDiscardRatio = *s
	}

	// 5) hot_tier_hit_ratio — 계약 metrics 에 칸이 없다. volumes[].metrics(metric_map)에 넣는다.
	//    값은 작업(job) 단위이므로 사유에 그 범위를 적는다. cache_hit_ratio(페이지 캐시)는 손대지 않는다.
	if g.HotTierHitRatio.OK {
		for i := range snap.Volumes {
			s := gluesysSample(g.HotTierHitRatio, gluesysredis.SourceJobStats+" hot_tier_hit_ratio", "pod")
			if s == nil {
				continue
			}
			s.Reason = strings.TrimSpace(s.Reason + "; 작업(job) 단위 값으로 볼륨별 측정이 아님")
			if snap.Volumes[i].Metrics == nil {
				snap.Volumes[i].Metrics = map[string]types.MetricSample{}
			}
			snap.Volumes[i].Metrics["hot_tier_hit_ratio"] = *s
		}
	}

	// 6) 티어·풀 메타 — 최상위 volumes[] 에는 칸이 없다. connection.volumes[](volume_ref)에 넣는다.
	if snap.Connection != nil && g.StorageTier.OK {
		reason := fmt.Sprintf("글루시스 작업 메타 storage_tier=%s", g.StorageTier.Value)
		if g.Stale {
			reason += " (수집 상태 stale)"
		}
		for i := range snap.Connection.Volumes {
			v := &snap.Connection.Volumes[i]
			v.StorageTier = g.StorageTier.Value
			v.TierSource = "gluesys"
			v.TierReason = reason
			if g.Pool.OK {
				v.Pool = g.Pool.Value
			}
			if t := gluesysText(g.VolumeID, gluesysredis.SourceMeta+" volume_id"); t != nil {
				v.VolumeID = t
			}
		}
	}

	// 7) 연결 식별자
	if snap.Connection != nil {
		if t := gluesysText(g.LustreJobID, gluesysredis.SourceMeta+" lustre_job_id"); t != nil {
			snap.Connection.LustreJobID = t
		}
		if t := gluesysText(g.StorageNodeID, gluesysredis.SourceMeta+" storage_node_id"); t != nil {
			snap.Connection.StorageNodeID = t
		}
		if t := gluesysText(g.RackID, gluesysredis.SourceMeta+" rack_id"); t != nil {
			snap.Connection.RackID = t
		}
	}

	// 8) 티어 풀 용량 — 볼륨 단위 statvfs 값(metrics.tier_*_bytes)은 그대로 두고 node_metrics 에 티어별로 넣는다.
	//    scope 는 비운다: 계약 enum 에 tier 가 없다(설계 메모 §4).
	applyTierCapacity(snap, g)
}

func applyTierCapacity(snap *types.StorageSnapshotV1, g *gluesysredis.Reading) {
	put := func(key string, f gluesysredis.Field, metric string) {
		s := gluesysSample(f, gluesysredis.SourceTierStats+" "+metric, "")
		if s == nil {
			return
		}
		if snap.NodeMetrics == nil {
			snap.NodeMetrics = &types.NodeMetrics{Node: snap.Node}
		}
		if snap.NodeMetrics.Metrics == nil {
			snap.NodeMetrics.Metrics = map[string]types.MetricSample{}
		}
		snap.NodeMetrics.Metrics[key] = *s
	}
	for tier, f := range g.TierTotalBytes {
		put("tier_total_bytes_"+tier, f, "keti.tier."+tier+".tier_total_bytes")
	}
	for tier, f := range g.TierUsedBytes {
		put("tier_used_bytes_"+tier, f, "keti.tier."+tier+".tier_used_bytes")
	}
}
