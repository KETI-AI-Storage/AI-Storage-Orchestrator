package gluesysredis

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureDir = "testdata/gluesys-v1"

// commandFile은 명령 문자열을 fixture 파일 이름으로 바꾼다(FixtureFiles 와 같은 규칙).
func commandFile(cmd string) string {
	return strings.NewReplacer("TS.RANGE ", "ts-", "JSON.GET ", "json-", ":", "_", ".", "-").Replace(cmd) + ".resp"
}

// scriptConn은 받은 명령에 맞는 RESP fixture 를 돌려주는 가짜 연결이다.
// 실제 클라이언트(EncodeCommand/Decode/TS.RANGE 해석)까지 함께 시험한다.
type scriptConn struct {
	t       *testing.T
	pending bytes.Buffer
	cmds    []string
	closed  bool
}

func (s *scriptConn) Write(p []byte) (int, error) {
	v, err := Decode(bufio.NewReader(bytes.NewReader(p)))
	if err != nil {
		return 0, err
	}
	var args []string
	for _, a := range v.Array {
		args = append(args, a.Str)
	}
	if len(args) == 0 {
		return 0, fmt.Errorf("빈 명령")
	}
	s.cmds = append(s.cmds, strings.Join(args, " "))
	switch strings.ToUpper(args[0]) {
	case "AUTH", "SELECT":
		s.pending.WriteString("+OK\r\n")
		return len(p), nil
	case "TIME":
		s.serveFile("TIME")
		return len(p), nil
	case "TS.RANGE", "JSON.GET":
		s.serveFile(strings.ToUpper(args[0]) + " " + args[1])
		return len(p), nil
	default:
		s.t.Fatalf("예상하지 못한 명령: %v", args)
		return 0, nil
	}
}

func (s *scriptConn) serveFile(cmd string) {
	b, err := os.ReadFile(filepath.Join(fixtureDir, commandFile(cmd)))
	if err != nil {
		// 키가 없는 경우를 흉내낸다(JSON.GET → null, TS.RANGE → 빈 배열).
		if strings.HasPrefix(cmd, "JSON.GET") {
			s.pending.WriteString("$-1\r\n")
		} else {
			s.pending.WriteString("*0\r\n")
		}
		return
	}
	s.pending.Write(b)
}

func (s *scriptConn) Read(p []byte) (int, error) {
	if s.pending.Len() == 0 {
		return 0, io.EOF
	}
	return s.pending.Read(p)
}

func (s *scriptConn) Close() error { s.closed = true; return nil }

func fixtureReader(t *testing.T) (*Reader, *scriptConn) {
	t.Helper()
	sc := &scriptConn{t: t}
	c := &client{cfg: Config{Addr: "fixture:6379", DB: 1, Timeout: time.Second}, conn: newConn(sc)}
	return NewReader(c, ReaderConfig{Tiers: []string{"NVMe", "HDD"}, RereadLookback: 10 * time.Minute, EventMax: 20000}), sc
}

// fixture RESP 바이트를 실제 클라이언트로 통과시켜 전 구간 값을 확인한다.
func TestFixtureEndToEndThroughRealClient(t *testing.T) {
	r, sc := fixtureReader(t)
	from, to := ts(FixtureWindowFrom), ts(FixtureWindowTo)
	got := r.Read(context.Background(), FixtureJob, from, to)

	const wantRead = 26214400.0 + 419430400.0                          // 445644800
	const wantWrite = 37748736.0 + 209715200.0 + 9961472.0 + 3145728.0 // 260571136
	if !got.DeviceReadBytes.OK || got.DeviceReadBytes.Value != wantRead {
		t.Fatalf("device_read_bytes = %+v, want %v", got.DeviceReadBytes, wantRead)
	}
	if !got.DeviceWriteBytes.OK || got.DeviceWriteBytes.Value != wantWrite {
		t.Fatalf("device_write_bytes = %+v, want %v", got.DeviceWriteBytes, wantWrite)
	}
	// 전 구간은 기준값 구간(first_seen+2×60초)을 포함하므로 partial 이어야 한다.
	if !got.DeviceReadBytes.Baseline || !got.DeviceWriteBytes.Baseline {
		t.Fatal("기준값 구간을 포함하는데 Baseline=false")
	}
	// 티어별 키는 전체 키와 같은 값이다. 전체 합이 2배가 되지 않았음을 위에서 확인했다.
	if got.DeviceReadBytesByTier["HDD"].Value != wantRead {
		t.Fatalf("HDD = %+v", got.DeviceReadBytesByTier["HDD"])
	}
	if got.DeviceReadBytesByTier["NVMe"].Value != 0 || got.DeviceWriteBytesByTier["NVMe"].Value != 0 {
		t.Fatalf("NVMe 티어는 0 이어야 한다: %+v %+v", got.DeviceReadBytesByTier["NVMe"], got.DeviceWriteBytesByTier["NVMe"])
	}
	if !got.AvgIOLatencyMS.OK || got.AvgIOLatencyMS.Value != 0.71 {
		t.Fatalf("avg_io_latency_ms = %+v", got.AvgIOLatencyMS)
	}
	if !got.HotTierHitRatio.OK || got.HotTierHitRatio.Value != 0 {
		t.Fatalf("hot_tier_hit_ratio = %+v (전부 HDD 이므로 0)", got.HotTierHitRatio)
	}
	if got.StorageNodeID.Value != "ExaStor2-A" || got.StorageTier.Value != "HDD" || got.VolumeID.Value != "clstvol" {
		t.Fatalf("meta = %+v %+v %+v", got.StorageNodeID, got.StorageTier, got.VolumeID)
	}
	if got.TierTotalBytes["HDD"].Value != 1099511627776 || got.TierUsedBytes["HDD"].Value != 549755813888 {
		t.Fatalf("티어 용량 = %+v %+v", got.TierTotalBytes["HDD"], got.TierUsedBytes["HDD"])
	}
	// 04:27:06 구간 문서: OPEN 144건, fid 는 64개가 반복된다 → 재개방 80건.
	if !got.RereadDiscardRatio.OK {
		t.Fatalf("reread 없음: %q", got.RereadDiscardRatio.Reason)
	}
	if want := 80.0 / 144.0; got.RereadDiscardRatio.Value != want {
		t.Fatalf("reread = %v, want %v", got.RereadDiscardRatio.Value, want)
	}
	// 라벨 필터·인덱스 열거를 쓰지 않는다.
	for _, c := range sc.cmds {
		if strings.Contains(c, "MRANGE") || strings.Contains(c, "FILTER") || strings.Contains(c, "keti:index:jobs") {
			t.Fatalf("금지된 질의: %q", c)
		}
	}
}

// 같은 io_events 문서를 반복해서 읽어도 이벤트가 쌓이지 않는다(키는 최신 문서 하나만 유지).
func TestFixtureRepeatedEventsPollDoesNotInflate(t *testing.T) {
	r, _ := fixtureReader(t)
	from, to := ts(FixtureWindowFrom), ts(FixtureWindowTo)
	var first float64
	for i := 0; i < 3; i++ {
		got := r.Read(context.Background(), FixtureJob, from, to)
		if i == 0 {
			first = got.RereadDiscardRatio.Value
		} else if got.RereadDiscardRatio.Value != first {
			t.Fatalf("%d 회차에서 비율이 바뀌었다: %v → %v", i, first, got.RereadDiscardRatio.Value)
		}
	}
	// window1 문서의 이벤트 수 = 144+144+144+1
	if n := r.EventCount(); n != 433 {
		t.Fatalf("누적 이벤트 = %d, want 433(중복 제거 실패)", n)
	}
}

// 두 번째 수집 구간 문서가 오면 새 이벤트만 더해진다.
func TestFixtureSecondWindowAddsOnlyNewEvents(t *testing.T) {
	tr := NewEventTracker(30*time.Minute, 20000)
	now := ts("2026-11-19T04:31:00Z")
	n1, err := tr.Observe(FixtureEventsWindow1(), now)
	if err != nil {
		t.Fatal(err)
	}
	n2, err := tr.Observe(FixtureEventsWindow2(), now)
	if err != nil {
		t.Fatal(err)
	}
	if n1 != 433 {
		t.Fatalf("1구간 = %d, want 433", n1)
	}
	if n2 == 0 {
		t.Fatal("2구간 이벤트가 하나도 안 들어갔다")
	}
	// 같은 문서를 다시 줘도 0건이어야 한다.
	again, err := tr.Observe(FixtureEventsWindow2(), now)
	if err != nil || again != 0 {
		t.Fatalf("재조회 = %d err=%v", again, err)
	}
}

// fixture 는 생성기 하나에서 나온다 — 저장소 사본이 생성기와 갈라지면 실패한다.
func TestFixtureFilesMatchGenerator(t *testing.T) {
	for name, want := range FixtureFiles() {
		got, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatalf("%s 없음: %v (go run ./cmd/gluesys-fixtures -out %s)", name, err, fixtureDir)
		}
		if string(got) != want {
			t.Fatalf("%s 가 생성기 출력과 다르다", name)
		}
	}
}

// fixture 에 비밀번호·토큰이 들어가지 않는다.
func TestFixtureHasNoSecrets(t *testing.T) {
	ents, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(fixtureDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(b))
		for _, bad := range []string{"password:", "passwd", "token", "secret"} {
			if strings.Contains(low, bad) {
				t.Fatalf("%s 에 %q 가 있다", e.Name(), bad)
			}
		}
	}
}

// 한 주기에 보내는 명령 수를 고정한다(메모 §11 의 조회량 계산 근거).
// 티어 T개일 때 4T+7: TIME 1 + meta 1 + device 2×(1+T) + 지연·핫티어 2 + 티어 용량 2T + io_events 1.
func TestCommandCountPerCycle(t *testing.T) {
	for _, tiers := range [][]string{{"NVMe", "HDD"}, {"HDD"}} {
		sc := &scriptConn{t: t}
		c := &client{cfg: Config{Addr: "fixture:6379", DB: 1, Timeout: time.Second}, conn: newConn(sc)}
		r := NewReader(c, ReaderConfig{Tiers: tiers, RereadLookback: 10 * time.Minute,
			Now: func() time.Time { return ts(FixtureWindowTo) }})
		r.Read(context.Background(), FixtureJob, ts(FixtureWindowFrom), ts(FixtureWindowTo))
		want := 4*len(tiers) + 7
		if len(sc.cmds) != want {
			t.Fatalf("티어 %d개: 명령 %d개, want %d\n%v", len(tiers), len(sc.cmds), want, sc.cmds)
		}
	}
}
