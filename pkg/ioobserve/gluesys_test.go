package ioobserve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/gluesysredis"
	"ai-storage-orchestrator/pkg/types"
)

func baseOpt() AssembleOptions {
	return AssembleOptions{NominalWindow: 60 * time.Second, Seq: 1}
}

func reading() *gluesysredis.Reading {
	return &gluesysredis.Reading{
		JobID:            "keti-lustre-probe-02",
		DeviceReadBytes:  gluesysredis.Field{Value: 26214400, OK: true},
		DeviceWriteBytes: gluesysredis.Field{Value: 9961472, OK: true},
		DeviceReadBytesByTier: map[string]gluesysredis.Field{
			"HDD": {Value: 26214400, OK: true}, "NVMe": {Value: 0, OK: true},
		},
		DeviceWriteBytesByTier: map[string]gluesysredis.Field{
			"HDD": {Value: 9961472, OK: true}, "NVMe": {Value: 0, OK: true},
		},
		AvgIOLatencyMS:     gluesysredis.Field{Value: 0.71, OK: true, Reason: gluesysredis.ReasonLatencyOSS},
		HotTierHitRatio:    gluesysredis.Field{Value: 0.25, OK: true, Reason: "작업이 읽은 바이트 중 NVMe 비율(페이지 캐시 적중률 아님)"},
		RereadDiscardRatio: gluesysredis.Field{Value: 1.0 / 3.0, OK: true, Reason: "글루시스 io_events 재개방 비율, 이벤트 지연 4~13분"},
		TierTotalBytes: map[string]gluesysredis.Field{
			"HDD": {Value: 1099511627776, OK: true}, "NVMe": {Value: 107374182400, OK: true},
		},
		TierUsedBytes: map[string]gluesysredis.Field{
			"HDD": {Value: 549755813888, OK: true}, "NVMe": {Value: 10737418240, OK: true},
		},
		LustreJobID:      gluesysredis.TextField{Value: "keti-lustre-probe-02", OK: true},
		StorageNodeID:    gluesysredis.TextField{Value: "ExaStor2-A", OK: true},
		RackID:           gluesysredis.TextField{Value: "rack-1", OK: true},
		VolumeID:         gluesysredis.TextField{Value: "clstvol", OK: true},
		StorageTier:      gluesysredis.TextField{Value: "HDD", OK: true},
		Pool:             gluesysredis.TextField{Value: "HDD", OK: true},
		CollectionStatus: "ok",
	}
}

func snapOff(t *testing.T) *types.StorageSnapshotV1 {
	t.Helper()
	t0 := time.Date(2026, 11, 19, 4, 29, 0, 0, time.UTC)
	return Assemble(ident(), obs(t0, 0, 1), obs(t0, 60, 2), baseOpt())
}

func snapWith(t *testing.T, g *gluesysredis.Reading) *types.StorageSnapshotV1 {
	t.Helper()
	t0 := time.Date(2026, 11, 19, 4, 29, 0, 0, time.UTC)
	opt := baseOpt()
	opt.Gluesys = g
	return Assemble(ident(), obs(t0, 0, 1), obs(t0, 60, 2), opt)
}

// 연동이 꺼져 있으면(Gluesys nil) 스냅샷 출력이 한 바이트도 달라지지 않아야 한다.
func TestGluesysOffIsByteIdenticalRegression(t *testing.T) {
	before, err := json.Marshal(snapOff(t))
	if err != nil {
		t.Fatal(err)
	}
	// nil 적용은 무조건 무연산이어야 한다.
	s := snapOff(t)
	applyGluesys(s, nil)
	after, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("연동 off 인데 출력이 달라졌다\nbefore=%s\nafter =%s", before, after)
	}
	// 빈 Reading(연동은 켜졌지만 전부 실패)도 기존 값을 덮지 않는다.
	s2 := snapOff(t)
	applyGluesys(s2, &gluesysredis.Reading{})
	empty, err := json.Marshal(s2)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(empty) {
		t.Fatalf("전부 실패한 Reading 이 기존 값을 바꿨다\nbefore=%s\nafter =%s", before, empty)
	}
}

func TestGluesysDeviceBytesBecomeMeasured(t *testing.T) {
	s := snapWith(t, reading())
	for name, got := range map[string]*types.MetricSample{
		"device_read_bytes": s.Metrics.DeviceReadBytes, "device_write_bytes": s.Metrics.DeviceWriteBytes,
	} {
		if got == nil || got.Value == nil {
			t.Fatalf("%s 값 없음: %+v", name, got)
		}
		if got.Availability != "available" || got.Quality != "measured" {
			t.Fatalf("%s = %s/%s, want available/measured", name, got.Availability, got.Quality)
		}
		if !strings.Contains(got.Source, "gluesys redis job_stats") {
			t.Fatalf("%s source=%q 에 출처가 없다", name, got.Source)
		}
		if got.Scope != "pod" {
			t.Fatalf("%s scope=%q, want pod", name, got.Scope)
		}
	}
	if *s.Metrics.DeviceReadBytes.Value != 26214400 || *s.Metrics.DeviceWriteBytes.Value != 9961472 {
		t.Fatalf("값이 다르다: r=%v w=%v", *s.Metrics.DeviceReadBytes.Value, *s.Metrics.DeviceWriteBytes.Value)
	}
}

func TestGluesysBaselineWindowStaysPartial(t *testing.T) {
	g := reading()
	g.DeviceReadBytes.Baseline = true
	g.DeviceReadBytes.Reason = gluesysredis.ReasonBaseline
	g.DeviceWriteBytes.Baseline = true
	g.DeviceWriteBytes.Reason = gluesysredis.ReasonBaseline
	s := snapWith(t, g)
	got := s.Metrics.DeviceReadBytes
	if got.Availability != "partial" || got.Quality != "proxy" {
		t.Fatalf("기준값 구간 = %s/%s, want partial/proxy", got.Availability, got.Quality)
	}
	if !strings.Contains(got.Reason, "기준값") {
		t.Fatalf("사유에 기준값 설명이 없다: %q", got.Reason)
	}
	// 기준값 구간이면 증폭률을 글루시스 값으로 바꾸지 않는다(분자가 불완전).
	if strings.Contains(s.Metrics.RWAmplification.Source, "gluesys") {
		t.Fatalf("기준값 구간인데 증폭률을 글루시스로 바꿨다: %+v", s.Metrics.RWAmplification)
	}
}

func TestGluesysFailureKeepsExistingValue(t *testing.T) {
	off := snapOff(t)
	g := &gluesysredis.Reading{DeviceReadBytes: gluesysredis.Field{Reason: "연결 거부"}}
	s := snapWith(t, g)
	b1, _ := json.Marshal(off.Metrics.DeviceReadBytes)
	b2, _ := json.Marshal(s.Metrics.DeviceReadBytes)
	if string(b1) != string(b2) {
		t.Fatalf("실패한 칸이 기존 값을 덮었다\n%s\n%s", b1, b2)
	}
}

func TestGluesysRWAmplificationUsesDeviceBytesOverProcIO(t *testing.T) {
	s := snapWith(t, reading())
	amp := s.Metrics.RWAmplification
	if amp.Availability != "available" || amp.Quality != "measured" {
		t.Fatalf("증폭률 = %s/%s, want available/measured", amp.Availability, amp.Quality)
	}
	if !strings.Contains(amp.Source, "gluesys") {
		t.Fatalf("출처에 글루시스가 없다: %q", amp.Source)
	}
	// 분모는 rchar+wchar(= app_read_bytes + app_write_bytes).
	rchar := *s.Metrics.AppReadBytes.Value
	wchar := *s.Metrics.AppWriteBytes.Value
	want := (26214400.0 + 9961472.0) / (rchar + wchar)
	if *amp.Value != want {
		t.Fatalf("증폭률 = %v, want %v", *amp.Value, want)
	}
}

func TestGluesysAvgLatencyCarriesOSSReason(t *testing.T) {
	s := snapWith(t, reading())
	got := s.Metrics.AvgIOLatencyMS
	if got == nil || got.Value == nil || *got.Value != 0.71 {
		t.Fatalf("avg_io_latency_ms = %+v", got)
	}
	if !strings.Contains(got.Reason, "OSS 서버 처리 시간") || !strings.Contains(got.Reason, "디스크 커밋 대기 제외") {
		t.Fatalf("사유가 규약과 다르다: %q", got.Reason)
	}
}

func TestGluesysHotTierRatioGoesToVolumeMetricsAndCacheHitUntouched(t *testing.T) {
	off := snapOff(t)
	s := snapWith(t, reading())
	if len(s.Volumes) == 0 {
		t.Fatal("볼륨이 없다")
	}
	for _, v := range s.Volumes {
		got, ok := v.Metrics["hot_tier_hit_ratio"]
		if !ok {
			t.Fatalf("볼륨 %s 에 hot_tier_hit_ratio 가 없다", v.PVC)
		}
		if got.Value == nil || *got.Value != 0.25 || got.Quality != "measured" {
			t.Fatalf("hot_tier_hit_ratio = %+v", got)
		}
		if !strings.Contains(got.Source, "gluesys") {
			t.Fatalf("출처에 글루시스가 없다: %q", got.Source)
		}
		if !strings.Contains(got.Reason, "페이지 캐시 적중률 아님") {
			t.Fatalf("사유에 구분 설명이 없다: %q", got.Reason)
		}
	}
	// cache_hit_ratio(페이지 캐시)는 그대로여야 한다.
	b1, _ := json.Marshal(off.Metrics.CacheHitRatio)
	b2, _ := json.Marshal(s.Metrics.CacheHitRatio)
	if string(b1) != string(b2) {
		t.Fatalf("cache_hit_ratio 가 바뀌었다\n%s\n%s", b1, b2)
	}
}

func TestGluesysTierMetadataOnConnectionVolumesAndStatvfsUntouched(t *testing.T) {
	off := snapOff(t)
	s := snapWith(t, reading())
	if s.Connection == nil || len(s.Connection.Volumes) == 0 {
		t.Fatal("connection.volumes 가 없다")
	}
	for _, v := range s.Connection.Volumes {
		if v.StorageTier != "HDD" || v.TierSource != "gluesys" || v.Pool != "HDD" {
			t.Fatalf("티어 메타 = %+v", v)
		}
		if v.TierReason == "" {
			t.Fatal("tier_reason 이 비었다")
		}
		if v.VolumeID == nil || v.VolumeID.Value != "clstvol" {
			t.Fatalf("volume_id = %+v", v.VolumeID)
		}
	}
	// 볼륨 단위 statvfs 값(metrics.tier_total_bytes/tier_used_bytes)은 그대로 둔다.
	for name, pair := range map[string][2]*types.MetricSample{
		"tier_total_bytes": {off.Metrics.TierTotalBytes, s.Metrics.TierTotalBytes},
		"tier_used_bytes":  {off.Metrics.TierUsedBytes, s.Metrics.TierUsedBytes},
	} {
		b1, _ := json.Marshal(pair[0])
		b2, _ := json.Marshal(pair[1])
		if string(b1) != string(b2) {
			t.Fatalf("%s (statvfs) 가 바뀌었다\n%s\n%s", name, b1, b2)
		}
	}
}

func TestGluesysTierPoolCapacityGoesToNodeMetrics(t *testing.T) {
	s := snapWith(t, reading())
	if s.NodeMetrics == nil || s.NodeMetrics.Metrics == nil {
		t.Fatal("node_metrics 가 없다")
	}
	for _, k := range []string{"tier_total_bytes_HDD", "tier_used_bytes_HDD", "tier_total_bytes_NVMe", "tier_used_bytes_NVMe"} {
		got, ok := s.NodeMetrics.Metrics[k]
		if !ok {
			t.Fatalf("%s 가 없다", k)
		}
		if got.Value == nil || got.Quality != "measured" || !strings.Contains(got.Source, "gluesys redis tier_stats") {
			t.Fatalf("%s = %+v", k, got)
		}
		// scope enum 에 tier 가 없어 비워 둔다(설계 메모 §4).
		if got.Scope != "" {
			t.Fatalf("%s scope=%q, want 빈 값", k, got.Scope)
		}
	}
	if *s.NodeMetrics.Metrics["tier_total_bytes_HDD"].Value != 1099511627776 {
		t.Fatalf("HDD 총량이 다르다: %v", *s.NodeMetrics.Metrics["tier_total_bytes_HDD"].Value)
	}
}

func TestGluesysConnectionIdentifiers(t *testing.T) {
	s := snapWith(t, reading())
	c := s.Connection
	if c.LustreJobID == nil || c.LustreJobID.Value != "keti-lustre-probe-02" || c.LustreJobID.Availability != "available" {
		t.Fatalf("lustre_job_id = %+v", c.LustreJobID)
	}
	if c.StorageNodeID == nil || c.StorageNodeID.Value != "ExaStor2-A" {
		t.Fatalf("storage_node_id = %+v", c.StorageNodeID)
	}
	if c.RackID == nil || c.RackID.Value != "rack-1" {
		t.Fatalf("rack_id = %+v", c.RackID)
	}
	if !strings.Contains(c.LustreJobID.Source, "gluesys") {
		t.Fatalf("출처에 글루시스가 없다: %q", c.LustreJobID.Source)
	}
}

func TestGluesysRereadRatioIsEstimated(t *testing.T) {
	s := snapWith(t, reading())
	got := s.Metrics.RereadDiscardRatio
	if got.Availability != "available" || got.Quality != "estimated" {
		t.Fatalf("reread = %s/%s, want available/estimated", got.Availability, got.Quality)
	}
	if got.Value == nil || *got.Value != 1.0/3.0 {
		t.Fatalf("reread 값 = %+v", got.Value)
	}
	if !strings.Contains(got.Source, "gluesys io_events reopen ratio") || !strings.Contains(got.Source, "4~13분") {
		t.Fatalf("출처 규약이 다르다: %q", got.Source)
	}
}

// 글루시스 값으로 바꾸지 않기로 한 칸은 off 와 동일해야 한다.
func TestGluesysDoesNotTouchOurOwnMeasurements(t *testing.T) {
	off := snapOff(t)
	s := snapWith(t, reading())
	pairs := map[string][2]interface{}{
		"random_read_ratio":    {off.Metrics.RandomReadRatio, s.Metrics.RandomReadRatio},
		"getattr_count":        {off.Metrics.GetattrCount, s.Metrics.GetattrCount},
		"readdir_count":        {off.Metrics.ReaddirCount, s.Metrics.ReaddirCount},
		"metadata_ops":         {off.Metrics.MetadataOps, s.Metrics.MetadataOps},
		"fsync_avg_latency_ms": {off.Metrics.FsyncAvgLatencyMS, s.Metrics.FsyncAvgLatencyMS},
		"small_file_ratio":     {off.Metrics.SmallFileRatio, s.Metrics.SmallFileRatio},
		"temp_space_peak":      {off.Metrics.TempSpacePeakBytes, s.Metrics.TempSpacePeakBytes},
		"storage_wait_ratio":   {off.Metrics.StorageWaitRatio, s.Metrics.StorageWaitRatio},
		"io_wait_ms":           {off.Metrics.IOWaitMS, s.Metrics.IOWaitMS},
		"queue_depth":          {off.Metrics.QueueDepth, s.Metrics.QueueDepth},
	}
	for name, p := range pairs {
		b1, _ := json.Marshal(p[0])
		b2, _ := json.Marshal(p[1])
		if string(b1) != string(b2) {
			t.Fatalf("%s 가 바뀌었다\n%s\n%s", name, b1, b2)
		}
	}
}

func TestGluesysStaleMarksSamplesStale(t *testing.T) {
	g := reading()
	g.CollectionStatus = "stale"
	g.Stale = true
	g.DeviceReadBytes.Stale = true
	g.LustreJobID.Stale = true
	s := snapWith(t, g)
	if !s.Metrics.DeviceReadBytes.Stale {
		t.Fatal("device_read_bytes 에 stale 이 없다")
	}
	if !s.Connection.LustreJobID.Stale {
		t.Fatal("lustre_job_id 에 stale 이 없다")
	}
}

// 계약(schema.json)의 availability↔quality↔value 규칙을 전체 스냅샷에서 지키는지 본다.
func TestGluesysSnapshotKeepsContractInvariants(t *testing.T) {
	s := snapWith(t, reading())
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(path string, v interface{})
	check := func(path string, m map[string]interface{}) {
		av, _ := m["availability"].(string)
		q, _ := m["quality"].(string)
		_, hasValue := m["value"]
		reason, _ := m["reason"].(string)
		switch av {
		case "available":
			if !hasValue {
				t.Errorf("%s: available 인데 value 가 없다", path)
			}
			if q != "measured" && q != "estimated" {
				t.Errorf("%s: available 인데 quality=%q", path, q)
			}
		case "partial":
			if !hasValue || reason == "" {
				t.Errorf("%s: partial 인데 value/reason 이 빈다", path)
			}
			if q != "proxy" {
				t.Errorf("%s: partial 인데 quality=%q", path, q)
			}
		case "unavailable":
			if hasValue {
				t.Errorf("%s: unavailable 인데 value 가 있다", path)
			}
			if q != "missing" {
				t.Errorf("%s: unavailable 인데 quality=%q", path, q)
			}
		default:
			t.Errorf("%s: availability=%q", path, av)
		}
		if src, _ := m["source"].(string); src == "" {
			t.Errorf("%s: source 가 비었다", path)
		}
	}
	walk = func(path string, v interface{}) {
		switch x := v.(type) {
		case map[string]interface{}:
			if _, ok := x["availability"]; ok {
				if _, isMetric := x["quality"]; isMetric {
					check(path, x)
					return
				}
			}
			for k, vv := range x {
				walk(path+"."+k, vv)
			}
		case []interface{}:
			for i, vv := range x {
				walk(path+"["+string(rune('0'+i))+"]", vv)
			}
		}
	}
	walk("$", doc)
}

// 결정: 글루시스 avg_io_latency_ms 는 Pod 단위 칸에만 기록하고 티어 판정 입력에는 넣지 않는다.
// 티어 지표(pkg/metrics/inefficiency.go 의 node_avg_io_latency_ms)는 node_metrics 의 같은 이름 값을 쓴다.
// 그래서 node_metrics["avg_io_latency_ms"] 는 블록 디바이스 값 그대로여야 한다.
func TestGluesysLatencyStaysOutOfNodeMetricsTierInput(t *testing.T) {
	off := snapOff(t)
	s := snapWith(t, reading())
	b1, _ := json.Marshal(off.NodeMetrics.Metrics["avg_io_latency_ms"])
	b2, _ := json.Marshal(s.NodeMetrics.Metrics["avg_io_latency_ms"])
	if string(b1) != string(b2) {
		t.Fatalf("node_metrics.avg_io_latency_ms(티어 판정 입력)가 바뀌었다\n%s\n%s", b1, b2)
	}
	if strings.Contains(string(b2), "gluesys") {
		t.Fatalf("티어 판정 입력에 글루시스 값이 들어갔다: %s", b2)
	}
	// Pod 단위 칸에는 들어가 있어야 한다.
	if s.Metrics.AvgIOLatencyMS == nil || !strings.Contains(s.Metrics.AvgIOLatencyMS.Source, "gluesys") {
		t.Fatalf("pod 칸에 글루시스 값이 없다: %+v", s.Metrics.AvgIOLatencyMS)
	}
	if s.Metrics.AvgIOLatencyMS.Scope != "pod" {
		t.Fatalf("scope = %q, want pod", s.Metrics.AvgIOLatencyMS.Scope)
	}
}

// 결정: 글루시스 collection_status 는 스냅샷 collection_status 에 섞지 않는다.
func TestGluesysCollectionStatusDoesNotChangeSnapshotStatus(t *testing.T) {
	off := snapOff(t)
	for _, st := range []string{"ok", "partial", "stale"} {
		g := reading()
		g.CollectionStatus = st
		g.Stale = st == "stale"
		g.DeviceReadBytes.Stale = g.Stale
		s := snapWith(t, g)
		if s.CollectionStatus != off.CollectionStatus {
			t.Fatalf("글루시스 %q 가 스냅샷 상태를 %q → %q 로 바꿨다", st, off.CollectionStatus, s.CollectionStatus)
		}
		if st == "stale" && !s.Metrics.DeviceReadBytes.Stale {
			t.Fatal("stale 인데 글루시스 칸에 stale 표시가 없다")
		}
		if st != "stale" && s.Metrics.DeviceReadBytes.Stale {
			t.Fatalf("%q 인데 stale 로 표시했다", st)
		}
	}
}

// assembleWith는 주어진 옵션으로 같은 관측에서 스냅샷을 만든다(티어 상한 시험 공용).
func assembleWith(t *testing.T, opt AssembleOptions) *types.StorageSnapshotV1 {
	t.Helper()
	t0 := time.Date(2026, 11, 19, 4, 29, 0, 0, time.UTC)
	return Assemble(ident(), obs(t0, 0, 1), obs(t0, 60, 2), opt)
}
