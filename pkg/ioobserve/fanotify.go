package ioobserve

import (
	"encoding/binary"
	"fmt"
	"sync"
	"time"
)

// fanotify 마스크 비트(linux/fanotify.h).
const (
	fanAccess     = 0x1
	fanModify     = 0x2
	fanCloseWrite = 0x8
	fanOpen       = 0x20
	fanOnDir      = 0x40000000
)

// FanotifyMask는 볼륨 마운트에 거는 관측 이벤트 마스크다.
const FanotifyMask = fanAccess | fanModify | fanCloseWrite | fanOpen | fanOnDir

// FanEvent는 fanotify_event_metadata 하나다.
type FanEvent struct {
	Mask uint64
	FD   int32
	PID  int32
}

// DecodeFanotify는 read(2)로 받은 fanotify 이벤트 버퍼를 디코딩한다.
func DecodeFanotify(buf []byte) ([]FanEvent, error) {
	var out []FanEvent
	for off := 0; off < len(buf); {
		if len(buf)-off < 24 {
			return out, fmt.Errorf("fanotify: short event (%d bytes)", len(buf)-off)
		}
		l := int(binary.LittleEndian.Uint32(buf[off:]))
		if l < 24 || off+l > len(buf) {
			return out, fmt.Errorf("fanotify: bad event_len %d", l)
		}
		out = append(out, FanEvent{
			Mask: binary.LittleEndian.Uint64(buf[off+8:]),
			FD:   int32(binary.LittleEndian.Uint32(buf[off+16:])),
			PID:  int32(binary.LittleEndian.Uint32(buf[off+20:])),
		})
		off += l
	}
	return out, nil
}

// IOEvent는 규격 io_events 항목(event_type, event_time, name)이다.
type IOEvent struct {
	Type string    `json:"event_type"`
	Time time.Time `json:"event_time"`
	Name string    `json:"name"`
}

// EventCounter는 볼륨 하나의 이벤트 유형별 누적 건수와 최근 이벤트를 보관한다.
// 커널은 읽히지 않은 같은 객체의 동일 이벤트를 병합하므로 건수는 하한값이다.
type EventCounter struct {
	mu     sync.Mutex
	counts map[string]int64
	recent []IOEvent
	max    int
}

// NewEventCounter는 최근 이벤트를 maxRecent개까지 보관하는 카운터를 만든다.
func NewEventCounter(maxRecent int) *EventCounter {
	return &EventCounter{counts: map[string]int64{}, max: maxRecent}
}

// classify는 마스크를 유형 목록으로 바꾼다. 디렉터리 ACCESS는 readdir로 센다.
// FAN_REPORT_FID가 아닌 그룹(NFS는 FID 미지원)에서는 커널이 FAN_ONDIR를 마스크에 싣지 않으므로
// 호출자가 이벤트 fd를 fstat해 dir 여부를 넘긴다.
func classify(mask uint64, dir bool) []string {
	dir = dir || mask&fanOnDir != 0
	var t []string
	if mask&fanOpen != 0 && !dir {
		t = append(t, "open")
	}
	if mask&fanAccess != 0 {
		if dir {
			t = append(t, "readdir")
		} else {
			t = append(t, "access")
		}
	}
	if mask&fanModify != 0 {
		t = append(t, "modify")
	}
	if mask&fanCloseWrite != 0 {
		t = append(t, "close_write")
	}
	return t
}

// Record는 이벤트 하나를 반영한다. isDir는 이벤트 대상이 디렉터리인지다.
func (c *EventCounter) Record(mask uint64, isDir bool, name string, at time.Time) {
	types := classify(mask, isDir)
	if len(types) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range types {
		c.counts[t]++
	}
	if c.max > 0 {
		c.recent = append(c.recent, IOEvent{Type: types[0], Time: at, Name: name})
		if len(c.recent) > c.max {
			c.recent = c.recent[len(c.recent)-c.max:]
		}
	}
}

// Counts는 누적 건수 사본이다.
func (c *EventCounter) Counts() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int64{}
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

// Recent는 최근 이벤트 사본이다.
func (c *EventCounter) Recent() []IOEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]IOEvent(nil), c.recent...)
}
