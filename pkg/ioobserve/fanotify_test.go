package ioobserve

import (
	"encoding/binary"
	"testing"
	"time"
)

func encodeEvent(mask uint64, fd int32) []byte {
	b := make([]byte, 24)
	binary.LittleEndian.PutUint32(b[0:], 24) // event_len
	b[4] = 3                                 // vers
	binary.LittleEndian.PutUint16(b[6:], 24) // metadata_len
	binary.LittleEndian.PutUint64(b[8:], mask)
	binary.LittleEndian.PutUint32(b[16:], uint32(fd))
	binary.LittleEndian.PutUint32(b[20:], 42) // pid
	return b
}

func TestDecodeAndClassifyFanotifyEvents(t *testing.T) {
	var buf []byte
	buf = append(buf, encodeEvent(fanAccess|fanOnDir, -1)...)      // readdir
	buf = append(buf, encodeEvent(fanOpen|fanAccess, -1)...)       // open+access (병합)
	buf = append(buf, encodeEvent(fanModify|fanCloseWrite, -1)...) // modify+close_write
	evs, err := DecodeFanotify(buf)
	if err != nil || len(evs) != 3 {
		t.Fatalf("decode = %v %v", evs, err)
	}
	c := NewEventCounter(4)
	now := time.Unix(100, 0)
	for _, e := range evs {
		c.Record(e.Mask, false, "f", now)
	}
	got := c.Counts()
	want := map[string]int64{"readdir": 1, "open": 1, "access": 1, "modify": 1, "close_write": 1}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %d (all %v)", k, got[k], got)
		}
	}
	c.Record(fanAccess|fanOpen, true, "d", now) // FID 미지원 그룹: 마스크에 ONDIR 없음
	if c.Counts()["readdir"] != 2 || c.Counts()["open"] != 1 {
		t.Fatalf("dir via fstat not counted as readdir: %v", c.Counts())
	}
	if len(c.Recent()) != 4 {
		t.Fatalf("recent = %v", c.Recent())
	}
	if _, err := DecodeFanotify([]byte{1, 2}); err == nil {
		t.Fatal("short buffer must error")
	}
}

func TestEventCounterRecentIsBounded(t *testing.T) {
	c := NewEventCounter(2)
	for i := 0; i < 5; i++ {
		c.Record(fanOpen, false, "x", time.Unix(int64(i), 0))
	}
	r := c.Recent()
	if len(r) != 2 || r[1].Time.Unix() != 4 {
		t.Fatalf("recent = %+v", r)
	}
}
