package ioobserve

import (
	"math"
	"testing"
	"time"
)

// /sys/block/<dev>/stat 17필드(커널 5.5+): reads merged sectors ticks writes merged sectors ticks inflight io_ticks time_in_queue ...
const blkA = " 1000 0 8000 500 2000 0 16000 1500 0 10000 20000 0 0 0 0 0 0"
const blkB = " 1600 0 9600 800 2400 0 19200 2100 3 12000 26000 0 0 0 0 0 0"

func TestBlockDelta(t *testing.T) {
	a, err := ParseBlockStat(blkA)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ParseBlockStat(blkB)
	m := BlockDelta(a, b, 10*time.Second)
	if m.ReadIOPS != 60 || m.WriteIOPS != 40 {
		t.Fatalf("iops = %+v", m)
	}
	// sectors 512B: read 1600*512/10, write 3200*512/10
	if m.ReadBps != 81920 || m.WriteBps != 163840 {
		t.Fatalf("bps = %+v", m)
	}
	// 지연 = Δ(read_ticks+write_ticks)/Δ(reads+writes) = (300+600)/(600+400) ms
	if math.Abs(m.AvgLatencyMS-0.9) > 1e-9 {
		t.Fatalf("lat = %v", m.AvgLatencyMS)
	}
	// 평균 대기열 = Δtime_in_queue(ms)/Δt(ms) = 6000/10000
	if math.Abs(m.AvgQueueDepth-0.6) > 1e-9 || m.InFlight != 3 {
		t.Fatalf("queue = %+v", m)
	}
	if m.ReadBytes != 819200 || m.WriteBytes != 1638400 {
		t.Fatalf("bytes = %+v", m)
	}
}

func TestBlockDeltaNoIO(t *testing.T) {
	a, _ := ParseBlockStat(blkA)
	m := BlockDelta(a, a, 10*time.Second)
	if m.LatencyAvailable {
		t.Fatal("latency without completed IO must be unavailable")
	}
}
