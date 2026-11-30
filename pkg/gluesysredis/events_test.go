package gluesysredis

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func eventsDoc(truncated bool, evs ...string) string {
	return fmt.Sprintf(`{"window_start":"2026-11-19T04:27:06Z","window_end":"2026-11-19T04:28:46Z",
	 "collection_window_start":"2026-11-19T04:27:06Z","collection_window_end":"2026-11-19T04:28:46Z",
	 "event_count":%d,"total_count":%d,"truncated":%v,"events":[%s]}`,
		len(evs), len(evs), truncated, strings.Join(evs, ","))
}

func ev(kind, t, fid string) string {
	return fmt.Sprintf(`{"event_type":%q,"event_time":%q,"fid":%q,"name":"x"}`, kind, t, fid)
}

func TestTrackerDedupsRepeatedDocument(t *testing.T) {
	// io_events 키는 최신 수집 구간 문서 하나만 유지되므로 같은 문서를 반복해서 읽는다.
	tr := NewEventTracker(10*time.Minute, 20000)
	doc := eventsDoc(false, ev("OPEN", "2026-11-19T04:27:06.100Z", "fidA"), ev("CLOSE", "2026-11-19T04:27:06.200Z", "fidA"))
	now := time.Date(2026, 11, 19, 4, 29, 0, 0, time.UTC)
	if n, err := tr.Observe(doc, now); err != nil || n != 2 {
		t.Fatalf("first observe added %d err=%v, want 2", n, err)
	}
	for i := 0; i < 5; i++ {
		if n, err := tr.Observe(doc, now); err != nil || n != 0 {
			t.Fatalf("repeat %d added %d err=%v, want 0", i, n, err)
		}
	}
	if got := tr.Len(); got != 2 {
		t.Fatalf("누적 이벤트 %d, want 2 (중복 제거 실패)", got)
	}
}

func TestTrackerRereadRatioCountsReopenOfSameFID(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Date(2026, 11, 19, 4, 30, 0, 0, time.UTC)
	_, err := tr.Observe(eventsDoc(false,
		ev("OPEN", "2026-11-19T04:25:00Z", "fidA"),
		ev("OPEN", "2026-11-19T04:26:00Z", "fidB"),
		ev("OPEN", "2026-11-19T04:27:00Z", "fidA"), // 재개방 1건
		ev("MTIME", "2026-11-19T04:27:30Z", "fidA"),
	), now)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	v, ok, reason := tr.RereadRatio(now)
	if !ok {
		t.Fatalf("want ratio, got unavailable (%s)", reason)
	}
	if v != 1.0/3.0 {
		t.Fatalf("ratio = %v, want 1/3 (OPEN 3건 중 재개방 1건)", v)
	}
}

func TestTrackerNoOpenIsUnavailableWithReason(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Date(2026, 11, 19, 4, 30, 0, 0, time.UTC)
	if _, err := tr.Observe(eventsDoc(false, ev("MTIME", "2026-11-19T04:29:00Z", "fidA")), now); err != nil {
		t.Fatalf("observe: %v", err)
	}
	v, ok, reason := tr.RereadRatio(now)
	if ok {
		t.Fatalf("want unavailable, got %v", v)
	}
	if !strings.Contains(reason, "OPEN") {
		t.Fatalf("사유에 OPEN 부재가 없다: %q", reason)
	}
}

func TestTrackerPrunesOutsideLookback(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Date(2026, 11, 19, 5, 0, 0, 0, time.UTC)
	// 04:25 이벤트는 10분 기간(04:50~05:00) 밖이다.
	if _, err := tr.Observe(eventsDoc(false,
		ev("OPEN", "2026-11-19T04:25:00Z", "fidA"),
		ev("OPEN", "2026-11-19T04:55:00Z", "fidB"),
	), now); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if got := tr.Len(); got != 1 {
		t.Fatalf("기간 밖 이벤트가 남았다: %d", got)
	}
	// fidB 는 처음 열렸으므로 재개방 0.
	v, ok, _ := tr.RereadRatio(now)
	if !ok || v != 0 {
		t.Fatalf("ratio=%v ok=%v, want 0/true", v, ok)
	}
}

func TestTrackerCapsEventCountAndReportsIt(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 3)
	now := time.Date(2026, 11, 19, 4, 30, 0, 0, time.UTC)
	var evs []string
	for i := 0; i < 10; i++ {
		evs = append(evs, ev("OPEN", fmt.Sprintf("2026-11-19T04:2%d:00Z", i%10), fmt.Sprintf("fid%d", i)))
	}
	if _, err := tr.Observe(eventsDoc(false, evs...), now); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if tr.Len() > 3 {
		t.Fatalf("상한 초과: %d", tr.Len())
	}
	if _, _, reason := tr.RereadRatio(now); !strings.Contains(reason, "상한") {
		t.Fatalf("상한 사유가 없다: %q", reason)
	}
}

func TestTrackerTruncatedDocumentSurfacesInReason(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Date(2026, 11, 19, 4, 30, 0, 0, time.UTC)
	if _, err := tr.Observe(eventsDoc(true, ev("OPEN", "2026-11-19T04:29:00Z", "fidA")), now); err != nil {
		t.Fatalf("observe: %v", err)
	}
	_, _, reason := tr.RereadRatio(now)
	if !strings.Contains(reason, "잘린") {
		t.Fatalf("truncated 사유가 없다: %q", reason)
	}
}

func TestTrackerBadDocumentIsErrorNotPanic(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Now()
	if _, err := tr.Observe("{not json", now); err == nil {
		t.Fatal("want error")
	}
	// 빈 문자열(키 없음)은 오류가 아니라 '추가 0건'이다.
	if n, err := tr.Observe("", now); err != nil || n != 0 {
		t.Fatalf("empty doc: n=%d err=%v", n, err)
	}
}

// ReJSON 은 경로를 주면 배열로 감싼 문서를 돌려준다. 둘 다 받아야 한다.
func TestTrackerAcceptsReJSONArrayWrapper(t *testing.T) {
	tr := NewEventTracker(10*time.Minute, 20000)
	now := time.Date(2026, 11, 19, 4, 30, 0, 0, time.UTC)
	doc := "[" + eventsDoc(false, ev("OPEN", "2026-11-19T04:29:00Z", "fidA")) + "]"
	if n, err := tr.Observe(doc, now); err != nil || n != 1 {
		t.Fatalf("wrapped doc: n=%d err=%v", n, err)
	}
}
