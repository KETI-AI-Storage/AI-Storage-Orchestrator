package ioobserve

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BlockStat은 /sys/block/<dev>/stat의 누적 카운터다(섹터는 512B 고정 단위).
type BlockStat struct {
	Reads, ReadSectors, ReadTicksMS    uint64
	Writes, WriteSectors, WriteTicksMS uint64
	InFlight, IOTicksMS, TimeInQueueMS uint64
}

// ParseBlockStat은 /sys/block/<dev>/stat 한 줄을 파싱한다(최소 11필드).
func ParseBlockStat(text string) (BlockStat, error) {
	f := strings.Fields(text)
	if len(f) < 11 {
		return BlockStat{}, fmt.Errorf("block stat: %d fields", len(f))
	}
	n := make([]uint64, 11)
	for i := 0; i < 11; i++ {
		v, err := strconv.ParseUint(f[i], 10, 64)
		if err != nil {
			return BlockStat{}, fmt.Errorf("block stat field %d: %w", i, err)
		}
		n[i] = v
	}
	return BlockStat{Reads: n[0], ReadSectors: n[2], ReadTicksMS: n[3], Writes: n[4], WriteSectors: n[6], WriteTicksMS: n[7],
		InFlight: n[8], IOTicksMS: n[9], TimeInQueueMS: n[10]}, nil
}

// BlockMetrics는 두 시점 BlockStat delta로 계산한 노드(디바이스) 단위 지표다.
type BlockMetrics struct {
	ReadIOPS, WriteIOPS   float64
	ReadBps, WriteBps     float64
	ReadBytes, WriteBytes float64
	AvgLatencyMS          float64
	LatencyAvailable      bool
	AvgQueueDepth         float64
	InFlight              uint64
	UtilRatio             float64
}

func sub(a, b uint64) float64 {
	if a < b {
		return 0
	}
	return float64(a - b)
}

// BlockDelta는 구간 지표를 계산한다. 평균 지연 = Δ(read+write ticks)/Δ완료건수,
// 평균 대기열 깊이 = Δtime_in_queue/Δt(커널 weighted time), in-flight는 종료 시점 순간값이다.
func BlockDelta(before, after BlockStat, window time.Duration) BlockMetrics {
	sec := window.Seconds()
	ms := float64(window.Milliseconds())
	m := BlockMetrics{InFlight: after.InFlight}
	if sec <= 0 {
		return m
	}
	reads, writes := sub(after.Reads, before.Reads), sub(after.Writes, before.Writes)
	m.ReadBytes = sub(after.ReadSectors, before.ReadSectors) * 512
	m.WriteBytes = sub(after.WriteSectors, before.WriteSectors) * 512
	m.ReadIOPS, m.WriteIOPS = reads/sec, writes/sec
	m.ReadBps, m.WriteBps = m.ReadBytes/sec, m.WriteBytes/sec
	if done := reads + writes; done > 0 {
		m.AvgLatencyMS = (sub(after.ReadTicksMS, before.ReadTicksMS) + sub(after.WriteTicksMS, before.WriteTicksMS)) / done
		m.LatencyAvailable = true
	}
	m.AvgQueueDepth = sub(after.TimeInQueueMS, before.TimeInQueueMS) / ms
	m.UtilRatio = sub(after.IOTicksMS, before.IOTicksMS) / ms
	return m
}
