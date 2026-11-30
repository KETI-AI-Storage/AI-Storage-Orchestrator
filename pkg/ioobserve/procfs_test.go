package ioobserve

import (
	"math"
	"testing"
)

const procIOA = `rchar: 1000
wchar: 2000
syscr: 10
syscw: 20
read_bytes: 4096
write_bytes: 8192
cancelled_write_bytes: 0
`
const procIOB = `rchar: 5000
wchar: 6000
syscr: 30
syscw: 40
read_bytes: 8192
write_bytes: 16384
cancelled_write_bytes: 4096
`

func TestParseProcIOAndDelta(t *testing.T) {
	a, err := ParseProcIO(procIOA)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := ParseProcIO(procIOB)
	d := b.Sub(a)
	if d.RChar != 4000 || d.WChar != 4000 || d.ReadBytes != 4096 || d.WriteBytes != 8192 || d.CancelledWriteBytes != 4096 {
		t.Fatalf("delta = %+v", d)
	}
	if _, err := ParseProcIO("garbage"); err == nil {
		t.Fatal("expected error for missing fields")
	}
}

func TestProcIOSubClampsExitedProcesses(t *testing.T) {
	// 프로세스가 종료돼 합계가 줄면 음수 delta를 0으로 막는다(카운터 역행은 증가량 아님).
	a := ProcIO{RChar: 10, ReadBytes: 10}
	b := ProcIO{RChar: 5, ReadBytes: 20}
	d := b.Sub(a)
	if d.RChar != 0 || d.ReadBytes != 10 {
		t.Fatalf("clamp = %+v", d)
	}
}

func TestPodAmplification(t *testing.T) {
	d := ProcIO{RChar: 4000, WChar: 4000, ReadBytes: 4096, WriteBytes: 8192, CancelledWriteBytes: 4096}
	v, ok := RWAmplification(d)
	// (read_bytes + write_bytes - cancelled) / (rchar + wchar) = 8192/8000
	if !ok || math.Abs(v-1.024) > 1e-9 {
		t.Fatalf("amp = %v ok=%v", v, ok)
	}
	if _, ok := RWAmplification(ProcIO{}); ok {
		t.Fatal("amp without app bytes must be unavailable")
	}
}

const netDev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  999999     100    0    0    0     0          0         0   999999     100    0    0    0     0       0          0
  eth0:  1000       10    0    0    0     0          0         0     2000      20    0    0    0     0       0          0
 flannel.1: 300 3 0 0 0 0 0 0 400 4 0 0 0 0 0 0
`

func TestParseNetDevExcludesLoopback(t *testing.T) {
	n, err := ParseNetDev(netDev)
	if err != nil {
		t.Fatal(err)
	}
	if n.RxBytes != 1300 || n.TxBytes != 2400 {
		t.Fatalf("net = %+v", n)
	}
}

const ioStat = `8:0 rbytes=1000 wbytes=2000 rios=1 wios=2 dbytes=0 dios=0
259:0 rbytes=500 wbytes=0 rios=5 wios=0 dbytes=0 dios=0
`

func TestParseCgroupIOStat(t *testing.T) {
	s := ParseCgroupIOStat(ioStat)
	if s.RBytes != 1500 || s.WBytes != 2000 || s.RIOs != 6 || s.WIOs != 2 || s.Devices != 2 {
		t.Fatalf("iostat = %+v", s)
	}
	if e := ParseCgroupIOStat(""); e.Devices != 0 {
		t.Fatalf("empty = %+v", e)
	}
}

func TestParsePressureSomeTotal(t *testing.T) {
	v, ok := ParsePressureSomeTotalUS("some avg10=0.00 avg60=0.05 avg300=0.02 total=743533403\nfull avg10=0.00 avg60=0.04 avg300=0.02 total=709274861\n")
	if !ok || v != 743533403 {
		t.Fatalf("pressure = %v %v", v, ok)
	}
	if _, ok := ParsePressureSomeTotalUS("nothing"); ok {
		t.Fatal("expected not ok")
	}
}
