package gluesysredis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 글루시스 수집 주기(초). device_* 바이트는 이 구간의 합계다.
const collectIntervalSeconds = 60

// baselineIntervals는 작업이 처음 잡힌 뒤 기준값으로만 쓰이는 수집 구간 수다.
// 실측: 612.5MiB 중 364MiB 가 이 구간에서 빠졌다. 그래서 이 구간과 겹치는 창은 partial 로 낮춘다.
const baselineIntervals = 2

// SourceJobStats 등은 스냅샷 source 문자열이다(계약의 source 는 자유 문자열).
const (
	SourceJobStats  = "gluesys redis job_stats"
	SourceTierStats = "gluesys redis tier_stats"
	SourceMeta      = "gluesys redis meta"
	SourceIOEvents  = "gluesys io_events reopen ratio, 4~13분 지연"

	// ReasonLatencyOSS는 avg_io_latency_ms 가 무엇인지 밝히는 고정 사유다.
	ReasonLatencyOSS = "OSS 서버 처리 시간(디스크 커밋 대기 제외)"
	// ReasonBaseline은 기준값 구간 사유다.
	ReasonBaseline = "작업이 처음 잡힌 뒤 처음 두 수집 구간은 기준값으로만 쓰여 I/O 가 빠짐(기준값 구간)"
	// ReasonNoJobID는 LUSTRE_JOBID 가 없을 때의 사유다.
	ReasonNoJobID = "파드에 LUSTRE_JOBID(애노테이션 keti.apollo/lustre-jobid)가 없어 글루시스 작업을 찾지 못함"
)

// Field는 글루시스에서 읽은 수치 한 칸이다.
type Field struct {
	Value    float64
	OK       bool
	Baseline bool // 기준값 구간과 겹쳐 값이 부족하다(partial 로 내린다)
	Stale    bool
	Reason   string
}

// TextField는 글루시스에서 읽은 문자열 한 칸이다.
type TextField struct {
	Value  string
	OK     bool
	Stale  bool
	Reason string
}

// Reading은 한 구간에 대해 글루시스에서 읽은 값 모음이다. 매핑은 소비하는 쪽(ioobserve)에서 한다.
type Reading struct {
	JobID string

	DeviceReadBytes  Field
	DeviceWriteBytes Field
	// 티어별 값은 증빙용으로 따로 든다. 전체 값에 **더하지 않는다**(전체 키에 이미 포함).
	DeviceReadBytesByTier  map[string]Field
	DeviceWriteBytesByTier map[string]Field

	AvgIOLatencyMS     Field
	HotTierHitRatio    Field
	RereadDiscardRatio Field

	TierTotalBytes map[string]Field
	TierUsedBytes  map[string]Field

	LustreJobID   TextField
	StorageNodeID TextField
	RackID        TextField
	VolumeID      TextField
	StorageTier   TextField
	Pool          TextField

	CollectionStatus string
	Stale            bool
	// ClockSkew는 Redis 서버 시계 - 우리 시계다. 값 보정에는 쓰지 않고 사유에만 적는다.
	ClockSkew time.Duration
}

// maxClockSkew는 쓸 수 있는 서버 시계 차이의 상한이다. 이보다 크면 보정하지 않는다
// (엉뚱한 구간을 읽는 것보다 값 없음이 낫다).
const maxClockSkew = time.Hour

// ReaderConfig는 읽기 동작 설정이다.
type ReaderConfig struct {
	Tiers          []string
	RereadLookback time.Duration
	EventMax       int
	// Now는 로컬 시계다(시험 주입용, 비면 time.Now).
	Now func() time.Time
}

// Dialer는 주기마다 새 연결을 만든다(연결이 끊겨도 다음 주기에 회복한다).
type Dialer func(ctx context.Context) (Querier, error)

// Reader는 한 작업의 글루시스 값을 구간마다 읽는다. io_events 누적 상태를 들고 있으므로 사이드카 수명 동안 하나를 쓴다.
type Reader struct {
	q      Querier
	dial   Dialer
	cfg    ReaderConfig
	events *EventTracker
}

// NewReader는 Querier 위에 읽기 로직을 올린다(시험·장수명 연결용).
func NewReader(q Querier, cfg ReaderConfig) *Reader {
	if len(cfg.Tiers) == 0 {
		cfg.Tiers = []string{"NVMe", "HDD"}
	}
	return &Reader{q: q, cfg: cfg, events: NewEventTracker(cfg.RereadLookback, cfg.EventMax)}
}

// NewDialReader는 주기마다 연결을 열고 닫는 Reader 를 만든다. 이벤트 누적 상태는 주기 사이에 유지된다.
func NewDialReader(d Dialer, cfg ReaderConfig) *Reader {
	if len(cfg.Tiers) == 0 {
		cfg.Tiers = []string{"NVMe", "HDD"}
	}
	return &Reader{dial: d, cfg: cfg, events: NewEventTracker(cfg.RereadLookback, cfg.EventMax)}
}

// allUnavailable은 연결 자체가 안 될 때 모든 칸을 사유만 있는 상태로 만든다.
func allUnavailable(jobID, reason string) *Reading {
	return &Reading{
		JobID:                  jobID,
		DeviceReadBytes:        failedField(reason),
		DeviceWriteBytes:       failedField(reason),
		DeviceReadBytesByTier:  map[string]Field{},
		DeviceWriteBytesByTier: map[string]Field{},
		AvgIOLatencyMS:         failedField(reason),
		HotTierHitRatio:        failedField(reason),
		RereadDiscardRatio:     failedField(reason),
		TierTotalBytes:         map[string]Field{},
		TierUsedBytes:          map[string]Field{},
		LustreJobID:            failedText(reason),
		StorageNodeID:          failedText(reason),
		RackID:                 failedText(reason),
		VolumeID:               failedText(reason),
		StorageTier:            failedText(reason),
		Pool:                   failedText(reason),
	}
}

// EventCount는 누적된 io_events 수다(중복 제거 후).
func (r *Reader) EventCount() int { return r.events.Len() }

func (r *Reader) now() time.Time {
	if r.cfg.Now != nil {
		return r.cfg.Now()
	}
	return time.Now()
}

// clockSkew는 Redis 서버 시계 - 로컬 시계다. 매 조회마다 다시 잰다.
// 구간 선택에만 쓰고, 기록하는 값·시각은 원본을 유지한다.
func (r *Reader) clockSkew(ctx context.Context) (time.Duration, string) {
	st, err := r.q.ServerTime(ctx)
	if err != nil || st.IsZero() {
		return 0, "Redis 서버 시계를 읽지 못해 구간 보정 없음"
	}
	d := st.Sub(r.now()).Truncate(time.Millisecond)
	if d > maxClockSkew || d < -maxClockSkew {
		return 0, fmt.Sprintf("서버 시계 차이 %s 가 상한 %s 를 넘어 구간 보정 없음", d, maxClockSkew)
	}
	if d == 0 {
		return 0, ""
	}
	return d, fmt.Sprintf("구간 선택에 Redis 서버 시계 차이 %s 보정(값·시각은 원본)", d)
}

// withNote는 사유에 설명을 덧붙인다(값은 바꾸지 않는다).
func withNote(f Field, note string) Field {
	if note == "" {
		return f
	}
	if f.Reason == "" {
		f.Reason = note
		return f
	}
	f.Reason = f.Reason + "; " + note
	return f
}

// jobMeta는 keti:meta:job:<job> 문서다.
type jobMeta struct {
	JobName          string `json:"job_name"`
	LustreJobID      string `json:"lustre_job_id"`
	CollectedAt      string `json:"collected_at"`
	FirstSeen        string `json:"first_seen"`
	VolumeID         string `json:"volume_id"`
	StorageNodeID    string `json:"storage_node_id"`
	RackID           string `json:"rack_id"`
	StorageTier      string `json:"storage_tier"`
	CollectionStatus string `json:"collection_status"`
	MountPath        string `json:"mount_path"` // 스토리지 에이전트 경로. PVC 구분에 쓰지 않는다.
}

func failedField(reason string) Field    { return Field{Reason: reason} }
func failedText(reason string) TextField { return TextField{Reason: reason} }
func queryFailReason(key string, err error) string {
	// err 에는 주소·명령만 들어간다(비밀번호는 Dial 단계에서만 쓰고 메시지에 싣지 않는다).
	return fmt.Sprintf("글루시스 Redis 질의 실패(%s): %v", key, err)
}

// sumRange는 (from, to] 구간 표본의 합이다. 연속한 창이 경계 표본을 두 번 세지 않게 한쪽을 열어 둔다.
func (r *Reader) sumRange(ctx context.Context, key string, from, to time.Time) (float64, int, error) {
	pts, err := r.q.TSRange(ctx, key, from.UnixMilli()+1, to.UnixMilli())
	if err != nil {
		return 0, 0, err
	}
	sum := 0.0
	for _, p := range pts {
		sum += p.Value
	}
	return sum, len(pts), nil
}

// lastRange는 (from, to] 구간의 마지막 표본이다.
func (r *Reader) lastRange(ctx context.Context, key string, from, to time.Time) (float64, bool, error) {
	pts, err := r.q.TSRange(ctx, key, from.UnixMilli()+1, to.UnixMilli())
	if err != nil {
		return 0, false, err
	}
	if len(pts) == 0 {
		return 0, false, nil
	}
	last := pts[0]
	for _, p := range pts[1:] {
		if p.TimestampMS >= last.TimestampMS {
			last = p
		}
	}
	return last.Value, true, nil
}

// baselineOverlap은 창이 first_seen 이후 기준값 구간과 겹치는지 본다.
func baselineOverlap(firstSeen time.Time, from, to time.Time) bool {
	if firstSeen.IsZero() {
		return false
	}
	end := firstSeen.Add(baselineIntervals * collectIntervalSeconds * time.Second)
	return from.Before(end) && to.After(firstSeen)
}

// Read는 [from, to] 구간의 글루시스 값을 읽는다. 어떤 실패도 오류로 올리지 않고 칸별 사유로 남긴다.
func (r *Reader) Read(ctx context.Context, jobID string, from, to time.Time) *Reading {
	jobID = strings.TrimSpace(jobID)
	if r.q == nil {
		if r.dial == nil {
			return allUnavailable(jobID, "글루시스 Redis 연결 설정 없음")
		}
		q, err := r.dial(ctx)
		if err != nil {
			return allUnavailable(jobID, err.Error())
		}
		// 주기마다 열고 닫는다. 이벤트 누적 상태(r.events)는 유지된다.
		r.q = q
		defer func() {
			_ = q.Close()
			r.q = nil
		}()
	}
	out := &Reading{
		JobID:                  jobID,
		DeviceReadBytesByTier:  map[string]Field{},
		DeviceWriteBytesByTier: map[string]Field{},
		TierTotalBytes:         map[string]Field{},
		TierUsedBytes:          map[string]Field{},
	}
	if jobID == "" {
		out.DeviceReadBytes = failedField(ReasonNoJobID)
		out.DeviceWriteBytes = failedField(ReasonNoJobID)
		out.AvgIOLatencyMS = failedField(ReasonNoJobID)
		out.HotTierHitRatio = failedField(ReasonNoJobID)
		out.RereadDiscardRatio = failedField(ReasonNoJobID)
		out.LustreJobID = failedText(ReasonNoJobID)
		out.StorageNodeID = failedText(ReasonNoJobID)
		out.RackID = failedText(ReasonNoJobID)
		out.VolumeID = failedText(ReasonNoJobID)
		out.StorageTier = failedText(ReasonNoJobID)
		out.Pool = failedText(ReasonNoJobID)
		return out
	}

	// 0) 서버 시계 차이를 매 조회마다 다시 잰다. 구간 선택(질의 범위·기준값 판정·이벤트 기간)에만 쓴다.
	skew, skewNote := r.clockSkew(ctx)
	out.ClockSkew = skew
	fromR, toR := from.Add(skew), to.Add(skew)

	// 1) meta — 기준값 구간 판정과 연결 정보에 쓴다.
	var meta jobMeta
	metaOK := false
	prefix := "keti.job." + jobID + "."
	if doc, err := r.q.JSONGet(ctx, "keti:meta:job:"+jobID); err != nil {
		reason := queryFailReason("keti:meta:job", err)
		out.LustreJobID, out.StorageNodeID, out.RackID = failedText(reason), failedText(reason), failedText(reason)
		out.VolumeID, out.StorageTier, out.Pool = failedText(reason), failedText(reason), failedText(reason)
	} else if strings.TrimSpace(doc) == "" {
		reason := "글루시스에 작업 메타(keti:meta:job:" + jobID + ")가 없음"
		out.LustreJobID, out.StorageNodeID, out.RackID = failedText(reason), failedText(reason), failedText(reason)
		out.VolumeID, out.StorageTier, out.Pool = failedText(reason), failedText(reason), failedText(reason)
	} else if err := json.Unmarshal([]byte(unwrapReJSON(doc)), &meta); err != nil {
		reason := "작업 메타 문서 해석 실패"
		out.LustreJobID, out.StorageNodeID, out.RackID = failedText(reason), failedText(reason), failedText(reason)
		out.VolumeID, out.StorageTier, out.Pool = failedText(reason), failedText(reason), failedText(reason)
	} else {
		metaOK = true
		out.CollectionStatus = strings.ToLower(strings.TrimSpace(meta.CollectionStatus))
		out.Stale = out.CollectionStatus == "stale"
		staleReason := ""
		if out.Stale {
			staleReason = "글루시스 수집 상태 stale(120초 이상 갱신 없음)"
		}
		text := func(v string) TextField {
			v = strings.TrimSpace(v)
			if v == "" {
				return failedText("글루시스 작업 메타에 값 없음")
			}
			return TextField{Value: v, OK: true, Stale: out.Stale, Reason: staleReason}
		}
		out.LustreJobID = text(firstNonBlank(meta.LustreJobID, meta.JobName))
		out.StorageNodeID = text(meta.StorageNodeID)
		out.RackID = text(meta.RackID)
		out.VolumeID = text(meta.VolumeID)
		out.StorageTier = text(meta.StorageTier)
		// pool 은 글루시스가 티어 단위로만 주므로 티어 이름을 풀 이름으로 쓴다(mount_path 는 쓰지 않는다).
		out.Pool = text(meta.StorageTier)
	}
	var firstSeen time.Time
	if metaOK && strings.TrimSpace(meta.FirstSeen) != "" {
		if t, err := time.Parse(time.RFC3339, meta.FirstSeen); err == nil {
			firstSeen = t.UTC()
		}
	}
	baseline := baselineOverlap(firstSeen, fromR, toR)

	// 2) device 바이트 — 전체 키만 합산한다.
	for _, spec := range []struct {
		metric string
		dst    *Field
		byTier map[string]Field
	}{
		{"device_read_bytes", &out.DeviceReadBytes, out.DeviceReadBytesByTier},
		{"device_write_bytes", &out.DeviceWriteBytes, out.DeviceWriteBytesByTier},
	} {
		key := prefix + spec.metric
		sum, n, err := r.sumRange(ctx, key, fromR, toR)
		switch {
		case err != nil:
			*spec.dst = failedField(queryFailReason(key, err))
		case n == 0:
			*spec.dst = withNote(failedField("구간에 글루시스 표본 없음("+key+")"), skewNote)
		default:
			f := Field{Value: sum, OK: true, Stale: out.Stale}
			if baseline {
				f.Baseline = true
				f.Reason = ReasonBaseline
			} else if out.Stale {
				f.Reason = "글루시스 수집 상태 stale(120초 이상 갱신 없음)"
			}
			*spec.dst = withNote(f, skewNote)
		}
		// 티어별 키는 증빙용으로 따로 읽는다. 전체 값에 더하지 않는다.
		for _, tier := range r.cfg.Tiers {
			tk := key + "." + tier
			tsum, tn, terr := r.sumRange(ctx, tk, fromR, toR)
			switch {
			case terr != nil:
				spec.byTier[tier] = failedField(queryFailReason(tk, terr))
			case tn == 0:
				spec.byTier[tier] = failedField("구간에 글루시스 표본 없음(" + tk + ")")
			default:
				spec.byTier[tier] = Field{Value: tsum, OK: true, Baseline: baseline, Stale: out.Stale}
			}
		}
	}

	// 3) 지연·핫티어 적중률 — 구간 마지막 표본
	for _, spec := range []struct {
		metric string
		dst    *Field
		reason string
	}{
		{"avg_io_latency_ms", &out.AvgIOLatencyMS, ReasonLatencyOSS},
		{"hot_tier_hit_ratio", &out.HotTierHitRatio, "작업이 읽은 바이트 중 NVMe 비율(페이지 캐시 적중률 아님)"},
	} {
		key := prefix + spec.metric
		v, ok, err := r.lastRange(ctx, key, fromR, toR)
		switch {
		case err != nil:
			*spec.dst = failedField(queryFailReason(key, err))
		case !ok:
			*spec.dst = failedField("구간에 글루시스 표본 없음(" + key + ")")
		default:
			*spec.dst = withNote(Field{Value: v, OK: true, Stale: out.Stale, Reason: spec.reason}, skewNote)
		}
	}

	// 4) 티어 풀 용량
	for _, tier := range r.cfg.Tiers {
		for _, spec := range []struct {
			metric string
			dst    map[string]Field
		}{
			{"tier_total_bytes", out.TierTotalBytes},
			{"tier_used_bytes", out.TierUsedBytes},
		} {
			key := "keti.tier." + tier + "." + spec.metric
			v, ok, err := r.lastRange(ctx, key, fromR, toR)
			switch {
			case err != nil:
				spec.dst[tier] = failedField(queryFailReason(key, err))
			case !ok:
				spec.dst[tier] = failedField("구간에 글루시스 표본 없음(" + key + ")")
			default:
				spec.dst[tier] = Field{Value: v, OK: true, Stale: out.Stale}
			}
		}
	}

	// 5) io_events → 재개방 비율
	if doc, err := r.q.JSONGet(ctx, "keti:io_events:"+jobID); err != nil {
		out.RereadDiscardRatio = failedField(queryFailReason("keti:io_events", err))
	} else {
		if _, perr := r.events.Observe(doc, toR); perr != nil {
			out.RereadDiscardRatio = failedField("io_events 문서 해석 실패")
		} else if v, ok, reason := r.events.RereadRatio(toR); ok {
			out.RereadDiscardRatio = Field{Value: v, OK: true, Stale: out.Stale, Reason: reason}
		} else {
			out.RereadDiscardRatio = failedField(reason)
		}
	}

	return out
}

func firstNonBlank(s ...string) string {
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
