package gluesysredis

// 시험용 fixture 정본. 값은 2026-11-19 실증 시험 실측값이다(작업 keti-lustre-probe-02,
// first_seen 2026-11-19T04:24:47Z, 전부 HDD, storage_node_id=ExaStor2-A).
//
// 4.80 에서는 실증 Redis 에 닿지 않는다. 여기서 만든 RESP 응답 바이트로 클라이언트·해석기까지
// 함께 시험한다(miniredis 는 TimeSeries/ReJSON 을 지원하지 않아 쓰지 않는다).

import (
	"fmt"
	"strings"
	"time"
)

// FixtureJob은 fixture 가 쓰는 작업 이름이다.
const FixtureJob = "keti-lustre-probe-02"

// FixtureFirstSeen은 작업이 처음 잡힌 시각(Redis 시계)이다.
const FixtureFirstSeen = "2026-11-19T04:24:47Z"

// FixtureWindowFrom/To는 fixture 응답이 담고 있는 구간이다.
const (
	FixtureWindowFrom = "2026-11-19T04:24:00Z"
	FixtureWindowTo   = "2026-11-19T04:31:00Z"
)

type fixturePoint struct {
	At    string
	Value string
}

var fixtureWriteBytes = []fixturePoint{
	{"2026-11-19T04:26:47Z", "37748736"},
	{"2026-11-19T04:27:47Z", "209715200"},
	{"2026-11-19T04:28:47Z", "9961472"},
	{"2026-11-19T04:29:47Z", "3145728"},
	{"2026-11-19T04:30:47Z", "0"},
}

var fixtureReadBytes = []fixturePoint{
	{"2026-11-19T04:29:47Z", "26214400"},
	{"2026-11-19T04:30:47Z", "419430400"},
}

var fixtureLatency = []fixturePoint{
	{"2026-11-19T04:28:47Z", "0.42"},
	{"2026-11-19T04:29:47Z", "0.71"},
}

// hot_tier_hit_ratio: 전부 HDD 에서 읽혔으므로 0 이다.
var fixtureHotTier = []fixturePoint{{"2026-11-19T04:30:47Z", "0"}}

var fixtureTier = map[string][]fixturePoint{
	"keti.tier.HDD.tier_total_bytes":  {{"2026-11-19T04:30:47Z", "1099511627776"}},
	"keti.tier.HDD.tier_used_bytes":   {{"2026-11-19T04:30:47Z", "549755813888"}},
	"keti.tier.NVMe.tier_total_bytes": {{"2026-11-19T04:30:47Z", "107374182400"}},
	"keti.tier.NVMe.tier_used_bytes":  {{"2026-11-19T04:30:47Z", "10737418240"}},
}

func mustMS(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.UTC().UnixMilli()
}

// respTSRange는 TS.RANGE 응답(중첩 배열)을 RESP 바이트로 만든다.
func respTSRange(points []fixturePoint) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(points))
	for _, p := range points {
		fmt.Fprintf(&b, "*2\r\n:%d\r\n$%d\r\n%s\r\n", mustMS(p.At), len(p.Value), p.Value)
	}
	return b.String()
}

// respBulk는 JSON.GET 응답(bulk string)을 RESP 바이트로 만든다.
func respBulk(doc string) string {
	return fmt.Sprintf("$%d\r\n%s\r\n", len(doc), doc)
}

func zeroed(points []fixturePoint) []fixturePoint {
	out := make([]fixturePoint, 0, len(points))
	for _, p := range points {
		out = append(out, fixturePoint{At: p.At, Value: "0"})
	}
	return out
}

const fixtureMetaDoc = `{"job_name":"keti-lustre-probe-02","lustre_job_id":"keti-lustre-probe-02",` +
	`"collected_at":"2026-11-19T04:30:47Z","first_seen":"2026-11-19T04:24:47Z","volume_id":"clstvol",` +
	`"storage_node_id":"ExaStor2-A","rack_id":"rack-1","storage_tier":"HDD","collection_status":"ok",` +
	`"mount_path":"/lustre/agent/clstvol"}`

// fixtureEvents는 두 수집 구간 문서다. 키는 최신 문서 하나만 유지되므로 반복 조회된다.
func fixtureEvents(windowStart, windowEnd string, counts map[string]int) string {
	var evs []string
	base, err := time.Parse(time.RFC3339, windowStart)
	if err != nil {
		panic(err)
	}
	i := 0
	for _, kind := range []string{"OPEN", "CLOSE", "CREAT", "MKDIR", "MTIME"} {
		for n := 0; n < counts[kind]; n++ {
			at := base.Add(time.Duration(i%90) * time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
			evs = append(evs, fmt.Sprintf(`{"event_type":%q,"event_time":%q,"fid":"0x200000401:0x%x:0x0","name":"f%d"}`,
				kind, at, n%64, n))
			i++
		}
	}
	total := 0
	for _, v := range counts {
		total += v
	}
	return fmt.Sprintf(`{"window_start":%q,"window_end":%q,"collection_window_start":%q,"collection_window_end":%q,`+
		`"event_count":%d,"total_count":%d,"truncated":false,"events":[%s]}`,
		windowStart, windowEnd, windowStart, windowEnd, total, total, strings.Join(evs, ","))
}

// FixtureCommandReplies는 "명령 인자" → RESP 응답 바이트 표다(키 이름으로만 고른다).
func FixtureCommandReplies() map[string]string {
	j := "keti.job." + FixtureJob + "."
	series := map[string][]fixturePoint{
		j + "device_write_bytes":      fixtureWriteBytes,
		j + "device_read_bytes":       fixtureReadBytes,
		j + "device_write_bytes.HDD":  fixtureWriteBytes,
		j + "device_read_bytes.HDD":   fixtureReadBytes,
		j + "device_write_bytes.NVMe": zeroed(fixtureWriteBytes),
		j + "device_read_bytes.NVMe":  zeroed(fixtureReadBytes),
		j + "avg_io_latency_ms":       fixtureLatency,
		j + "hot_tier_hit_ratio":      fixtureHotTier,
	}
	for k, v := range fixtureTier {
		series[k] = v
	}
	out := map[string]string{}
	for key, pts := range series {
		out["TS.RANGE "+key] = respTSRange(pts)
	}
	out["JSON.GET keti:meta:job:"+FixtureJob] = respBulk(fixtureMetaDoc)
	out["JSON.GET keti:io_events:"+FixtureJob] = respBulk(FixtureEventsWindow1())
	out["TIME"] = "*2\r\n$10\r\n1795000000\r\n$6\r\n000000\r\n"
	return out
}

// FixtureEventsWindow1은 04:27:06~04:28:46 구간 문서다(OPEN144/CLOSE144/CREAT144/MKDIR1).
func FixtureEventsWindow1() string {
	return fixtureEvents("2026-11-19T04:27:06Z", "2026-11-19T04:28:46Z",
		map[string]int{"OPEN": 144, "CLOSE": 144, "CREAT": 144, "MKDIR": 1})
}

// FixtureEventsWindow2는 04:28:46~04:29:00 구간 문서다(OPEN457/CLOSE456/CREAT56).
func FixtureEventsWindow2() string {
	return fixtureEvents("2026-11-19T04:28:46Z", "2026-11-19T04:29:00Z",
		map[string]int{"OPEN": 457, "CLOSE": 456, "CREAT": 56})
}

// FixtureFiles는 fixture 파일 이름 → 내용이다.
func FixtureFiles() map[string]string {
	files := map[string]string{
		"meta-job.json":          fixtureMetaDoc + "\n",
		"io-events-window1.json": FixtureEventsWindow1() + "\n",
		"io-events-window2.json": FixtureEventsWindow2() + "\n",
	}
	for cmd, reply := range FixtureCommandReplies() {
		name := strings.NewReplacer("TS.RANGE ", "ts-", "JSON.GET ", "json-", ":", "_", ".", "-").Replace(cmd)
		files[name+".resp"] = reply
	}
	return files
}

// FixtureREADME는 fixture 디렉터리 설명이다.
const FixtureREADME = `# 글루시스 Redis 연동 fixture (gluesys-v1)

2026-11-19 실증 시험 실측값으로 만든 시험 입력이다. 생성기는
` + "`go run ./cmd/gluesys-fixtures -out <dir>`" + ` 하나이므로 사본끼리 갈라지지 않는다.

- ` + "`ts-*.resp`" + `  : TS.RANGE 응답(RESP 바이트). 구간은 04:24:00~04:31:00.
- ` + "`json-*.resp`" + `: JSON.GET 응답(RESP bulk string).
- ` + "`meta-job.json`" + ` / ` + "`io-events-window*.json`" + ` : 사람이 읽기 위한 원본 문서.

주의
- 티어별 키(` + "`…device_read_bytes.HDD`" + `)는 전체 키와 같은 값이다. 둘을 더하면 2배가 된다.
- ` + "`device_*_bytes`" + ` 는 first_seen(2026-11-19T04:24:47Z) 이후 처음 두 수집 구간이 기준값으로만
  쓰여 I/O 가 빠져 있다. 전체 구간 fixture 는 그 구간을 포함하므로 partial 로 판정되는 것이 정상이다.
- 실제 폴링 기록 ` + "`poll.jsonl`" + ` 은 생성기가 만들지 않는다. 실측 파일을 따로 복사해 둔다(지어내지 않는다).
- 비밀번호·토큰은 fixture 에 넣지 않는다.
`
