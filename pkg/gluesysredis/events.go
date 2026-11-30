package gluesysredis

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// IOEvent는 keti:io_events:<job> 문서의 이벤트 한 건이다.
type IOEvent struct {
	EventType string `json:"event_type"`
	EventTime string `json:"event_time"` // RFC3339 ms UTC
	FID       string `json:"fid"`
	Name      string `json:"name"`
}

// ioEventsDoc은 keti:io_events:<job> 문서다. 최신 수집 구간 하나만 유지된다.
type ioEventsDoc struct {
	WindowStart           string    `json:"window_start"`
	WindowEnd             string    `json:"window_end"`
	CollectionWindowStart string    `json:"collection_window_start"`
	CollectionWindowEnd   string    `json:"collection_window_end"`
	EventCount            int       `json:"event_count"`
	TotalCount            int       `json:"total_count"`
	Truncated             bool      `json:"truncated"`
	Events                []IOEvent `json:"events"`
}

type eventKey struct {
	fid, at, kind string
}

type storedEvent struct {
	key  eventKey
	at   time.Time
	kind string
	fid  string
}

// EventTracker는 반복 조회되는 io_events 문서를 중복 없이 누적하고 재개방 비율을 낸다.
// 동시 사용은 하지 않는다(사이드카가 한 주기에 한 번 호출).
type EventTracker struct {
	lookback  time.Duration
	max       int
	seen      map[eventKey]struct{}
	events    []storedEvent
	truncated bool
	capped    bool
}

// NewEventTracker는 되돌아보기 기간과 누적 상한으로 추적기를 만든다.
func NewEventTracker(lookback time.Duration, max int) *EventTracker {
	if lookback <= 0 {
		lookback = 10 * time.Minute
	}
	if max <= 0 {
		max = 20000
	}
	return &EventTracker{lookback: lookback, max: max, seen: map[eventKey]struct{}{}}
}

// unwrapReJSON은 ReJSON 이 경로 질의에서 배열로 감싸 주는 경우를 벗긴다.
func unwrapReJSON(doc string) string {
	s := strings.TrimSpace(doc)
	if !strings.HasPrefix(s, "[") {
		return s
	}
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(s), &arr); err != nil || len(arr) == 0 {
		return s
	}
	return string(arr[0])
}

// Observe는 문서를 읽어 새 이벤트만 누적한다. 돌려주는 수는 새로 추가된 건수다.
// 빈 문서(키 없음)는 오류가 아니다.
func (t *EventTracker) Observe(doc string, now time.Time) (int, error) {
	if strings.TrimSpace(doc) == "" {
		return 0, nil
	}
	var d ioEventsDoc
	if err := json.Unmarshal([]byte(unwrapReJSON(doc)), &d); err != nil {
		return 0, fmt.Errorf("io_events 문서 해석 실패: %w", err)
	}
	if d.Truncated {
		t.truncated = true
	}
	added := 0
	for _, e := range d.Events {
		at, err := time.Parse(time.RFC3339, e.EventTime)
		if err != nil {
			// 시각을 못 읽으면 중복 판정 기준이 없으므로 버린다(수를 늘리지 않는다).
			continue
		}
		k := eventKey{fid: e.FID, at: e.EventTime, kind: strings.ToUpper(strings.TrimSpace(e.EventType))}
		if _, dup := t.seen[k]; dup {
			continue
		}
		t.seen[k] = struct{}{}
		t.events = append(t.events, storedEvent{key: k, at: at.UTC(), kind: k.kind, fid: e.FID})
		added++
	}
	t.prune(now)
	return added, nil
}

// prune은 되돌아보기 기간을 벗어난 이벤트와 상한 초과분을 버린다.
func (t *EventTracker) prune(now time.Time) {
	cut := now.Add(-t.lookback)
	kept := t.events[:0]
	for _, e := range t.events {
		if e.at.Before(cut) {
			delete(t.seen, e.key)
			continue
		}
		kept = append(kept, e)
	}
	t.events = kept
	if len(t.events) > t.max {
		sort.SliceStable(t.events, func(i, j int) bool { return t.events[i].at.Before(t.events[j].at) })
		drop := len(t.events) - t.max
		for _, e := range t.events[:drop] {
			delete(t.seen, e.key)
		}
		t.events = append(t.events[:0], t.events[drop:]...)
		t.capped = true
	}
}

// Len은 누적된 이벤트 수다.
func (t *EventTracker) Len() int { return len(t.events) }

// RereadRatio는 되돌아보기 기간 안에서 "이미 같은 fid 의 OPEN 이 있었던 OPEN" 의 비율이다.
// 두 번째 반환값이 false 면 값 없음이고, 세 번째는 사유(값이 있을 때는 한계 설명)다.
func (t *EventTracker) RereadRatio(now time.Time) (float64, bool, string) {
	t.prune(now)
	opens := make([]storedEvent, 0, len(t.events))
	for _, e := range t.events {
		if e.kind == "OPEN" {
			opens = append(opens, e)
		}
	}
	notes := []string{"글루시스 io_events 재개방 비율, 이벤트 지연 4~13분"}
	if t.truncated {
		notes = append(notes, "수집 문서가 잘린(truncated) 구간 포함")
	}
	if t.capped {
		notes = append(notes, fmt.Sprintf("누적 이벤트 상한 %d 초과분 버림", t.max))
	}
	note := strings.Join(notes, "; ")
	if len(opens) == 0 {
		return 0, false, "되돌아보는 기간에 OPEN 이벤트 없음; " + note
	}
	sort.SliceStable(opens, func(i, j int) bool { return opens[i].at.Before(opens[j].at) })
	seenFID := map[string]bool{}
	reopen := 0
	for _, e := range opens {
		if seenFID[e.fid] {
			reopen++
			continue
		}
		seenFID[e.fid] = true
	}
	return float64(reopen) / float64(len(opens)), true, note
}
