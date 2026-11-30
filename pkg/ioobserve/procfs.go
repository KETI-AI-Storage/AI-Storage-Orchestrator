// Package ioobserve는 실제 워크로드를 관측해 규격 v0.3 지표를 계산하는 순수 파서·계산기다.
// 커널/FS 카운터의 전/후 delta만 사용하고, 측정할 수 없으면 값 대신 기능적 사유를 남긴다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package ioobserve

import (
	"bufio"
	"fmt"
	"strconv"
	"strings"
)

// ProcIO는 /proc/<pid>/io 카운터다.
// RChar/WChar는 read/write 계열 syscall이 요청한 바이트(파일 외 소켓·파이프 포함),
// ReadBytes/WriteBytes는 스토리지 계층에서 가져오거나 더티로 만든 바이트다(NFS에서는 클라이언트
// 페이지캐시 미스·더티 바이트이며 블록 디바이스 바이트가 아니다).
type ProcIO struct {
	RChar, WChar, SyscR, SyscW uint64
	ReadBytes, WriteBytes      uint64
	CancelledWriteBytes        uint64
}

// ParseProcIO는 /proc/<pid>/io 텍스트를 파싱한다. 필수 필드가 없으면 에러다.
func ParseProcIO(text string) (ProcIO, error) {
	var p ProcIO
	fields := map[string]*uint64{
		"rchar": &p.RChar, "wchar": &p.WChar, "syscr": &p.SyscR, "syscw": &p.SyscW,
		"read_bytes": &p.ReadBytes, "write_bytes": &p.WriteBytes, "cancelled_write_bytes": &p.CancelledWriteBytes,
	}
	seen := 0
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		dst, known := fields[strings.TrimSpace(k)]
		if !known {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return ProcIO{}, fmt.Errorf("parse %s: %w", k, err)
		}
		*dst = n
		seen++
	}
	if seen < 6 {
		return ProcIO{}, fmt.Errorf("proc io: missing fields (%d found)", seen)
	}
	return p, nil
}

// Add는 여러 프로세스의 카운터를 합산한다.
func (p ProcIO) Add(o ProcIO) ProcIO {
	return ProcIO{p.RChar + o.RChar, p.WChar + o.WChar, p.SyscR + o.SyscR, p.SyscW + o.SyscW,
		p.ReadBytes + o.ReadBytes, p.WriteBytes + o.WriteBytes, p.CancelledWriteBytes + o.CancelledWriteBytes}
}

// Sub는 p-before delta다. 프로세스 종료로 합계가 줄어든 필드는 0으로 막는다(증가량이 아님).
func (p ProcIO) Sub(before ProcIO) ProcIO {
	d := func(a, b uint64) uint64 {
		if a < b {
			return 0
		}
		return a - b
	}
	return ProcIO{d(p.RChar, before.RChar), d(p.WChar, before.WChar), d(p.SyscR, before.SyscR), d(p.SyscW, before.SyscW),
		d(p.ReadBytes, before.ReadBytes), d(p.WriteBytes, before.WriteBytes), d(p.CancelledWriteBytes, before.CancelledWriteBytes)}
}

// RWAmplification은 /proc/<pid>/io의 스토리지 계층 바이트와 요청 바이트의 비율을 계산한다.
// 이 분자는 규격의 OST device 바이트가 아니므로 호출자는 proxy로 표기해야 한다.
func RWAmplification(d ProcIO) (float64, bool) {
	app := float64(d.RChar + d.WChar)
	if app <= 0 {
		return 0, false
	}
	actual := float64(d.ReadBytes+d.WriteBytes) - float64(d.CancelledWriteBytes)
	if actual < 0 {
		actual = 0
	}
	return actual / app, true
}

// NetDev는 네트워크 네임스페이스의 인터페이스 합계(lo 제외)다.
type NetDev struct{ RxBytes, TxBytes uint64 }

// ParseNetDev는 /proc/<pid>/net/dev를 파싱해 lo를 제외한 rx/tx 바이트를 합산한다.
func ParseNetDev(text string) (NetDev, error) {
	var n NetDev
	found := false
	for _, line := range strings.Split(text, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.Contains(name, "|") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 16 {
			continue
		}
		found = true
		if strings.TrimSpace(name) == "lo" {
			continue
		}
		rx, err1 := strconv.ParseUint(f[0], 10, 64)
		tx, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 != nil || err2 != nil {
			return NetDev{}, fmt.Errorf("net/dev: bad counters for %s", name)
		}
		n.RxBytes += rx
		n.TxBytes += tx
	}
	if !found {
		return NetDev{}, fmt.Errorf("net/dev: no interfaces")
	}
	return n, nil
}

// CgroupIOStat은 cgroup v2 io.stat의 디바이스 합계다.
type CgroupIOStat struct {
	RBytes, WBytes, RIOs, WIOs uint64
	Devices                    int
}

// ParseCgroupIOStat은 io.stat 텍스트를 디바이스 전체로 합산한다. 빈 텍스트는 Devices=0이다.
func ParseCgroupIOStat(text string) CgroupIOStat {
	var s CgroupIOStat
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		s.Devices++
		for _, kv := range f[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				continue
			}
			switch k {
			case "rbytes":
				s.RBytes += n
			case "wbytes":
				s.WBytes += n
			case "rios":
				s.RIOs += n
			case "wios":
				s.WIOs += n
			}
		}
	}
	return s
}

// ParsePressureSomeTotalUS는 io.pressure의 "some ... total=N"(µs 누적 stall)을 반환한다.
func ParsePressureSomeTotalUS(text string) (uint64, bool) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "total="); ok {
				n, err := strconv.ParseUint(v, 10, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}
