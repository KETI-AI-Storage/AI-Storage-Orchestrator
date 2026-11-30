package gluesysredis

import (
	"context"
	"strings"
	"testing"
	"time"
)

const probeJob = "keti-lustre-probe-02"

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func ms(s string) int64 { return ts(s).UnixMilli() }

// probeQuerier는 11/19 실증 시험 실측값을 그대로 담은 가짜 Redis 다.
func probeQuerier() *fakeQuerier {
	write := []Point{
		{ms("2026-11-19T04:26:47Z"), 37748736},
		{ms("2026-11-19T04:27:47Z"), 209715200},
		{ms("2026-11-19T04:28:47Z"), 9961472},
		{ms("2026-11-19T04:29:47Z"), 3145728},
		{ms("2026-11-19T04:30:47Z"), 0},
	}
	read := []Point{
		{ms("2026-11-19T04:29:47Z"), 26214400},
		{ms("2026-11-19T04:30:47Z"), 419430400},
	}
	zero := func(src []Point) []Point {
		out := make([]Point, 0, len(src))
		for _, p := range src {
			out = append(out, Point{p.TimestampMS, 0})
		}
		return out
	}
	j := "keti.job." + probeJob + "."
	return &fakeQuerier{
		Now: ts("2026-11-19T04:31:00Z"),
		Series: map[string][]Point{
			j + "device_write_bytes":          write,
			j + "device_read_bytes":           read,
			j + "device_write_bytes.HDD":      write, // 전체 키와 같은 값 — 더하면 2배가 된다
			j + "device_read_bytes.HDD":       read,
			j + "device_write_bytes.NVMe":     zero(write),
			j + "device_read_bytes.NVMe":      zero(read),
			j + "avg_io_latency_ms":           {{ms("2026-11-19T04:28:47Z"), 0.42}, {ms("2026-11-19T04:29:47Z"), 0.71}},
			j + "hot_tier_hit_ratio":          {{ms("2026-11-19T04:29:47Z"), 0.0}},
			"keti.tier.HDD.tier_total_bytes":  {{ms("2026-11-19T04:30:47Z"), 1099511627776}},
			"keti.tier.HDD.tier_used_bytes":   {{ms("2026-11-19T04:30:47Z"), 549755813888}},
			"keti.tier.NVMe.tier_total_bytes": {{ms("2026-11-19T04:30:47Z"), 107374182400}},
			"keti.tier.NVMe.tier_used_bytes":  {{ms("2026-11-19T04:30:47Z"), 10737418240}},
		},
		Docs: map[string]string{
			"keti:meta:job:" + probeJob: `{"job_name":"` + probeJob + `","lustre_job_id":"` + probeJob + `",
			 "collected_at":"2026-11-19T04:30:47Z","first_seen":"2026-11-19T04:24:47Z","volume_id":"clstvol",
			 "storage_node_id":"ExaStor2-A","rack_id":"rack-1","storage_tier":"HDD","collection_status":"ok",
			 "mount_path":"/lustre/agent/clstvol"}`,
			"keti:io_events:" + probeJob: eventsDoc(false,
				ev("OPEN", "2026-11-19T04:28:50Z", "fid-1"),
				ev("CLOSE", "2026-11-19T04:28:51Z", "fid-1"),
				ev("OPEN", "2026-11-19T04:29:10Z", "fid-1"),
				ev("OPEN", "2026-11-19T04:29:20Z", "fid-2"),
			),
		},
	}
}

// localNow는 시험에서 쓰는 로컬 시계(관측 구간 끝 무렵)다.
var localNow = ts("2026-11-19T04:31:00Z")

func testReader(q Querier) *Reader {
	return NewReader(q, ReaderConfig{Tiers: []string{"NVMe", "HDD"}, RereadLookback: 10 * time.Minute, EventMax: 20000,
		Now: func() time.Time { return localNow }})
}

func TestReadDeviceBytesSumsWholeKeyOnly(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	// 04:29:00~04:31:00 — 읽기 표본 두 개(26214400 + 419430400)
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if !got.DeviceReadBytes.OK {
		t.Fatalf("device_read_bytes 없음: %q", got.DeviceReadBytes.Reason)
	}
	const want = 26214400.0 + 419430400.0
	if got.DeviceReadBytes.Value != want {
		t.Fatalf("device_read_bytes = %v, want %v (티어별 키를 이중 합산했을 가능성)", got.DeviceReadBytes.Value, want)
	}
	// 티어별 값은 따로 들고 있어야 한다(전체에 더하지 않는다).
	if got.DeviceReadBytesByTier["HDD"].Value != want {
		t.Fatalf("HDD 티어 값 = %v, want %v", got.DeviceReadBytesByTier["HDD"].Value, want)
	}
	if v := got.DeviceReadBytesByTier["NVMe"].Value; v != 0 {
		t.Fatalf("NVMe 티어 값 = %v, want 0", v)
	}
	for _, c := range q.Calls {
		if strings.Contains(c, "MRANGE") || strings.Contains(c, "FILTER") {
			t.Fatalf("라벨 필터 질의를 썼다: %q", c)
		}
	}
}

func TestReadBaselineWindowIsPartial(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	// first_seen 04:24:47 → 처음 두 수집 구간은 04:26:47 까지. 그 구간과 겹치는 창은 partial.
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:25:00Z"), ts("2026-11-19T04:27:00Z"))
	if !got.DeviceWriteBytes.OK {
		t.Fatalf("값이 있어야 한다(기준값 구간이라도 partial 로 남긴다): %q", got.DeviceWriteBytes.Reason)
	}
	if !got.DeviceWriteBytes.Baseline {
		t.Fatal("기준값 구간인데 Baseline=false")
	}
	if !strings.Contains(got.DeviceWriteBytes.Reason, "기준값") {
		t.Fatalf("사유에 기준값 설명이 없다: %q", got.DeviceWriteBytes.Reason)
	}
	// 기준값 구간을 벗어난 창은 measured 여야 한다.
	later := r.Read(context.Background(), probeJob, ts("2026-11-19T04:28:00Z"), ts("2026-11-19T04:29:00Z"))
	if later.DeviceWriteBytes.Baseline {
		t.Fatal("기준값 구간이 아닌데 Baseline=true")
	}
	if later.DeviceWriteBytes.Value != 9961472 {
		t.Fatalf("device_write_bytes = %v, want 9961472", later.DeviceWriteBytes.Value)
	}
}

func TestReadLatencyAndHotTierAndMeta(t *testing.T) {
	r := testReader(probeQuerier())
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if !got.AvgIOLatencyMS.OK || got.AvgIOLatencyMS.Value != 0.71 {
		t.Fatalf("avg_io_latency_ms = %+v, want 0.71(구간 마지막 표본)", got.AvgIOLatencyMS)
	}
	if !got.HotTierHitRatio.OK || got.HotTierHitRatio.Value != 0 {
		t.Fatalf("hot_tier_hit_ratio = %+v, want 0", got.HotTierHitRatio)
	}
	if got.LustreJobID.Value != probeJob || got.StorageNodeID.Value != "ExaStor2-A" {
		t.Fatalf("meta 매핑 실패: %+v / %+v", got.LustreJobID, got.StorageNodeID)
	}
	if got.StorageTier.Value != "HDD" || got.VolumeID.Value != "clstvol" || got.RackID.Value != "rack-1" {
		t.Fatalf("meta 매핑 실패: tier=%+v vol=%+v rack=%+v", got.StorageTier, got.VolumeID, got.RackID)
	}
	if got.CollectionStatus != "ok" || got.Stale {
		t.Fatalf("collection_status=%q stale=%v", got.CollectionStatus, got.Stale)
	}
	if got.TierTotalBytes["HDD"].Value != 1099511627776 || got.TierUsedBytes["NVMe"].Value != 10737418240 {
		t.Fatalf("티어 용량 매핑 실패: %+v / %+v", got.TierTotalBytes, got.TierUsedBytes)
	}
	// mount_path 는 스토리지 에이전트 경로라 PVC 구분에 쓰지 않는다 → Reading 에 PVC 로 싣지 않는다.
	if strings.Contains(strings.ToLower(got.Pool.Value), "/lustre") {
		t.Fatalf("mount_path 를 pool 로 쓰고 있다: %+v", got.Pool)
	}
}

func TestReadRereadRatioFromEvents(t *testing.T) {
	r := testReader(probeQuerier())
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if !got.RereadDiscardRatio.OK {
		t.Fatalf("reread 비율 없음: %q", got.RereadDiscardRatio.Reason)
	}
	// OPEN 3건(fid-1 두 번, fid-2 한 번) 중 재개방 1건
	if got.RereadDiscardRatio.Value != 1.0/3.0 {
		t.Fatalf("reread = %v, want 1/3", got.RereadDiscardRatio.Value)
	}
	if !strings.Contains(got.RereadDiscardRatio.Reason, "4~13분") {
		t.Fatalf("지연 설명이 없다: %q", got.RereadDiscardRatio.Reason)
	}
}

// 같은 io_events 문서를 반복해서 읽어도 재개방 비율이 흔들리지 않아야 한다.
func TestReadRepeatedEventsDocumentDoesNotInflate(t *testing.T) {
	r := testReader(probeQuerier())
	var first float64
	for i := 0; i < 4; i++ {
		got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
		if i == 0 {
			first = got.RereadDiscardRatio.Value
			continue
		}
		if got.RereadDiscardRatio.Value != first {
			t.Fatalf("반복 조회 %d 회차에서 비율이 바뀌었다: %v → %v", i, first, got.RereadDiscardRatio.Value)
		}
	}
	if n := r.EventCount(); n != 4 {
		t.Fatalf("누적 이벤트 %d, want 4(중복 제거 실패)", n)
	}
}

func TestReadPartialFailureOnlyAffectsThatField(t *testing.T) {
	q := probeQuerier()
	q.Fail = map[string]bool{"keti.job." + probeJob + ".avg_io_latency_ms": true}
	r := testReader(q)
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if got.AvgIOLatencyMS.OK {
		t.Fatal("실패한 키는 값이 없어야 한다")
	}
	if got.AvgIOLatencyMS.Reason == "" {
		t.Fatal("실패 사유가 비었다")
	}
	if !got.DeviceReadBytes.OK {
		t.Fatalf("다른 칸이 같이 떨어졌다: %q", got.DeviceReadBytes.Reason)
	}
}

func TestReadAllFailuresAreReasonsNotPanic(t *testing.T) {
	q := probeQuerier()
	q.FailAll = true
	r := testReader(q)
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	for name, f := range map[string]Field{
		"device_read_bytes": got.DeviceReadBytes, "device_write_bytes": got.DeviceWriteBytes,
		"avg_io_latency_ms": got.AvgIOLatencyMS, "hot_tier_hit_ratio": got.HotTierHitRatio,
		"reread_discard_ratio": got.RereadDiscardRatio,
	} {
		if f.OK {
			t.Fatalf("%s 는 값이 없어야 한다", name)
		}
		if f.Reason == "" {
			t.Fatalf("%s 사유가 비었다", name)
		}
	}
	if got.LustreJobID.OK {
		t.Fatal("meta 도 실패해야 한다")
	}
}

func TestReadStaleCollectionStatusMarksStale(t *testing.T) {
	q := probeQuerier()
	q.Docs["keti:meta:job:"+probeJob] = strings.Replace(q.Docs["keti:meta:job:"+probeJob], `"collection_status":"ok"`, `"collection_status":"stale"`, 1)
	r := testReader(q)
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if !got.Stale || got.CollectionStatus != "stale" {
		t.Fatalf("stale 반영 실패: %v %q", got.Stale, got.CollectionStatus)
	}
}

// 작업 인덱스(ZSET)를 열거하지 않는다 — 우리 JobID 로만 조회한다.
func TestReadNeverTouchesJobIndex(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	for _, c := range q.Calls {
		if strings.Contains(c, "keti:index:jobs") {
			t.Fatalf("작업 인덱스를 조회했다: %q", c)
		}
	}
}

func TestReadEmptyJobIDDoesNoQueries(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	got := r.Read(context.Background(), "  ", ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if len(q.Calls) != 0 {
		t.Fatalf("JobID 가 없는데 질의했다: %v", q.Calls)
	}
	if got.DeviceReadBytes.OK || !strings.Contains(got.DeviceReadBytes.Reason, "LUSTRE_JOBID") {
		t.Fatalf("사유에 JobID 부재가 없다: %+v", got.DeviceReadBytes)
	}
}

func TestReadDoesNotQueryTierKeysForSumming(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	// 전체 키와 티어 키를 모두 읽는 것은 맞지만, 합산은 전체 키만 쓴다(값 시험에서 확인).
	if !q.called("TS.RANGE keti.job." + probeJob + ".device_read_bytes") {
		t.Fatal("전체 키를 읽지 않았다")
	}
	if !q.called("TS.RANGE keti.job." + probeJob + ".device_read_bytes.HDD") {
		t.Fatal("티어 키를 읽지 않았다(증빙용)")
	}
}

func TestDialReaderDialFailureIsReasonsOnly(t *testing.T) {
	r := NewDialReader(func(context.Context) (Querier, error) { return nil, errDialTest }, ReaderConfig{})
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if got.DeviceReadBytes.OK || got.LustreJobID.OK {
		t.Fatal("접속 실패인데 값이 있다")
	}
	if !strings.Contains(got.DeviceReadBytes.Reason, "접속") {
		t.Fatalf("접속 실패 사유가 없다: %q", got.DeviceReadBytes.Reason)
	}
}

func TestDialReaderClosesEachCycleAndKeepsEventState(t *testing.T) {
	q := probeQuerier()
	closed := 0
	r := NewDialReader(func(context.Context) (Querier, error) {
		return &countingQuerier{fakeQuerier: q, closed: &closed}, nil
	}, ReaderConfig{Tiers: []string{"HDD"}, RereadLookback: 10 * time.Minute})
	for i := 0; i < 3; i++ {
		r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	}
	if closed != 3 {
		t.Fatalf("주기마다 닫지 않았다: closed=%d", closed)
	}
	if n := r.EventCount(); n != 4 {
		t.Fatalf("이벤트 누적 상태가 유지되지 않았다: %d", n)
	}
}

// skewedQuerier는 Redis 서버 시계가 로컬보다 skew 만큼 늦은 상황을 만든다.
// 표본 시각도 모두 그만큼 이르다(저장된 값 자체는 그대로).
func skewedQuerier(skew time.Duration) *fakeQuerier {
	src := probeQuerier()
	out := &fakeQuerier{
		Series: map[string][]Point{},
		Docs:   map[string]string{},
		Now:    localNow.Add(skew), // 서버 시계
	}
	for k, pts := range src.Series {
		shifted := make([]Point, 0, len(pts))
		for _, p := range pts {
			shifted = append(shifted, Point{TimestampMS: p.TimestampMS + skew.Milliseconds(), Value: p.Value})
		}
		out.Series[k] = shifted
	}
	for k, v := range src.Docs {
		out.Docs[k] = v
	}
	return out
}

// 보정하면 로컬 구간에 맞는 표본이 붙는다. 값은 원본 그대로다.
//
// skew=-150초면 로컬 (04:30:00, 04:31:00] 은 서버 시계 (04:27:30, 04:28:30] 이고,
// 그 안에 있는 읽기 표본은 419430400 하나다(로컬 04:30:47 에 해당).
func TestClockSkewCorrectionPicksRightWindow(t *testing.T) {
	const skew = -150 * time.Second
	q := skewedQuerier(skew)
	r := NewReader(q, ReaderConfig{Tiers: []string{"HDD"}, RereadLookback: 10 * time.Minute, Now: func() time.Time { return localNow }})
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:30:00Z"), ts("2026-11-19T04:31:00Z"))
	if !got.DeviceReadBytes.OK || got.DeviceReadBytes.Value != 419430400 {
		t.Fatalf("보정 후 device_read_bytes = %+v, want 419430400", got.DeviceReadBytes)
	}
	if got.ClockSkew != skew {
		t.Fatalf("ClockSkew = %s, want %s", got.ClockSkew, skew)
	}
	if !strings.Contains(got.DeviceReadBytes.Reason, "보정") {
		t.Fatalf("보정 사실이 사유에 없다: %q", got.DeviceReadBytes.Reason)
	}
	// 기준값 판정도 같은(서버) 시계로 한다 — 이 구간은 기준값 구간을 지났다.
	if got.DeviceReadBytes.Baseline {
		t.Fatal("서버 시계 04:27:30 이후 구간은 기준값 구간이 아니다")
	}
	// 보정은 구간 선택에만 쓴다: 이른 로컬 구간은 서버 시계로 기준값 구간에 들어간다.
	early := r.Read(context.Background(), probeJob, ts("2026-11-19T04:28:00Z"), ts("2026-11-19T04:29:00Z"))
	if !early.DeviceWriteBytes.OK || early.DeviceWriteBytes.Value != 9961472 {
		t.Fatalf("보정 후 device_write_bytes = %+v, want 9961472", early.DeviceWriteBytes)
	}
	if !early.DeviceWriteBytes.Baseline {
		t.Fatal("서버 시계 (04:25:30, 04:26:30] 은 기준값 구간이다")
	}
}

// 보정하지 않으면 같은 로컬 구간에 표본이 붙지 않는다(엉뚱한 구간을 본다).
func TestClockSkewWithoutCorrectionMisses(t *testing.T) {
	q := skewedQuerier(-150 * time.Second)
	q.TimeFail = true
	r := NewReader(q, ReaderConfig{Tiers: []string{"HDD"}, RereadLookback: 10 * time.Minute, Now: func() time.Time { return localNow }})
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:30:00Z"), ts("2026-11-19T04:31:00Z"))
	if got.DeviceReadBytes.OK {
		t.Fatalf("보정 없이 값이 붙었다: %+v", got.DeviceReadBytes)
	}
	if got.ClockSkew != 0 {
		t.Fatalf("보정 불가인데 ClockSkew=%s", got.ClockSkew)
	}
	if !strings.Contains(got.DeviceReadBytes.Reason, "보정") {
		t.Fatalf("보정 불가 사유가 없다: %q", got.DeviceReadBytes.Reason)
	}
}

// 시계 차이는 매 조회마다 다시 잰다.
func TestClockSkewMeasuredEveryRead(t *testing.T) {
	q := probeQuerier()
	r := testReader(q)
	for i := 0; i < 3; i++ {
		r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	}
	if q.TimeCalls != 3 {
		t.Fatalf("TIME 호출 %d회, want 3(매 조회마다)", q.TimeCalls)
	}
}

// 말이 안 되는 시계 차이는 쓰지 않는다(구간이 엉뚱한 곳으로 가지 않게).
func TestClockSkewImplausibleIsIgnored(t *testing.T) {
	q := skewedQuerier(-150 * time.Second)
	q.Now = localNow.Add(-3 * time.Hour)
	r := NewReader(q, ReaderConfig{Tiers: []string{"HDD"}, Now: func() time.Time { return localNow }})
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:28:00Z"), ts("2026-11-19T04:29:00Z"))
	if got.ClockSkew != 0 {
		t.Fatalf("상한을 넘는 차이를 썼다: %s", got.ClockSkew)
	}
	if !strings.Contains(got.DeviceWriteBytes.Reason, "상한") {
		t.Fatalf("상한 초과 사유가 없다: %q", got.DeviceWriteBytes.Reason)
	}
}

// 60초 구간마다 끊어 읽을 때 기준값 구간만 partial 이고 나머지는 measured 여야 한다.
func TestPerIntervalBaselineThenMeasured(t *testing.T) {
	r := testReader(probeQuerier())
	win := func(toStr string) *Reading {
		to := ts(toStr)
		return r.Read(context.Background(), probeJob, to.Add(-60*time.Second), to)
	}
	// first_seen 04:24:47 → 처음 두 수집 구간은 04:25:47, 04:26:47.
	// 04:25:47 구간에는 표본이 없다(실측 첫 표본이 04:26:47) → 값 없음.
	if w := win("2026-11-19T04:25:47Z"); w.DeviceWriteBytes.OK {
		t.Fatalf("04:25:47 구간에 값이 있다: %+v", w.DeviceWriteBytes)
	}
	// 04:26:47 구간은 기준값 구간 → partial.
	w := win("2026-11-19T04:26:47Z")
	if !w.DeviceWriteBytes.OK || w.DeviceWriteBytes.Value != 37748736 {
		t.Fatalf("04:26:47 device_write_bytes = %+v, want 37748736", w.DeviceWriteBytes)
	}
	if !w.DeviceWriteBytes.Baseline {
		t.Fatal("04:26:47 구간은 기준값 구간이어야 한다(partial)")
	}
	// 04:27:47 부터는 measured.
	w = win("2026-11-19T04:27:47Z")
	if !w.DeviceWriteBytes.OK || w.DeviceWriteBytes.Value != 209715200 || w.DeviceWriteBytes.Baseline {
		t.Fatalf("04:27:47 device_write_bytes = %+v, want 209715200 measured", w.DeviceWriteBytes)
	}
	w = win("2026-11-19T04:29:47Z")
	if !w.DeviceReadBytes.OK || w.DeviceReadBytes.Value != 26214400 || w.DeviceReadBytes.Baseline {
		t.Fatalf("04:29:47 device_read_bytes = %+v, want 26214400 measured", w.DeviceReadBytes)
	}
	if !w.DeviceWriteBytes.OK || w.DeviceWriteBytes.Value != 3145728 || w.DeviceWriteBytes.Baseline {
		t.Fatalf("04:29:47 device_write_bytes = %+v, want 3145728 measured", w.DeviceWriteBytes)
	}
	w = win("2026-11-19T04:30:47Z")
	if !w.DeviceReadBytes.OK || w.DeviceReadBytes.Value != 419430400 || w.DeviceReadBytes.Baseline {
		t.Fatalf("04:30:47 device_read_bytes = %+v, want 419430400 measured", w.DeviceReadBytes)
	}
	// 연속한 구간이 경계 표본을 두 번 세지 않는다.
	if w2 := win("2026-11-19T04:31:47Z"); w2.DeviceReadBytes.OK {
		t.Fatalf("04:30:47 표본이 다음 구간에도 들어갔다: %+v", w2.DeviceReadBytes)
	}
}

// 글루시스 collection_status=partial 은 글루시스 칸을 stale 로 만들지 않는다(stale 일 때만).
func TestCollectionStatusPartialDoesNotMarkStale(t *testing.T) {
	q := probeQuerier()
	q.Docs["keti:meta:job:"+probeJob] = strings.Replace(q.Docs["keti:meta:job:"+probeJob],
		`"collection_status":"ok"`, `"collection_status":"partial"`, 1)
	r := testReader(q)
	got := r.Read(context.Background(), probeJob, ts("2026-11-19T04:29:00Z"), ts("2026-11-19T04:31:00Z"))
	if got.CollectionStatus != "partial" {
		t.Fatalf("collection_status = %q", got.CollectionStatus)
	}
	if got.Stale || got.DeviceReadBytes.Stale || got.LustreJobID.Stale {
		t.Fatal("partial 인데 stale 로 표시했다")
	}
}
