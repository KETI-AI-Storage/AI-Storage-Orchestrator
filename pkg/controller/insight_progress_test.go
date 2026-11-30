package controller

import (
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// v2.13 item 6: 사이드카가 보낸 진행 읽기를 파드별로 최신 것만 보관한다.
func TestInsightControllerKeepsLatestProgressPerPod(t *testing.T) {
	c := NewInsightController()
	now := time.Now()
	for _, rate := range []float64{10, 20} {
		if _, err := c.ReceiveReport(&types.InsightReport{PodName: "p", PodNamespace: "ns", TraceID: "tr",
			Progress: &types.ProgressReading{Status: "measured", RateSamplesPerSec: rate, ObservedAt: now}}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok := c.LatestProgress("ns", "p")
	if !ok || got.RateSamplesPerSec != 20 || got.TraceID != "tr" {
		t.Fatalf("got %+v ok=%v", got, ok)
	}
	if _, ok := c.LatestProgress("ns", "other"); ok {
		t.Fatal("unknown pod returned progress")
	}
}

// 트리거 신호용: 파드별 최고 처리율 대비 현재 하락 비율(측정된 읽기만).
func TestProgressDropFromPeak(t *testing.T) {
	c := NewInsightController()
	now := time.Now()
	for _, rate := range []float64{20, 40, 10} {
		c.ReceiveReport(&types.InsightReport{PodName: "p", PodNamespace: "ns", TraceID: "tr",
			Progress: &types.ProgressReading{Status: "measured", RateSamplesPerSec: rate, ObservedAt: now}})
	}
	c.ReceiveReport(&types.InsightReport{PodName: "q", PodNamespace: "ns", Progress: &types.ProgressReading{Status: "unavailable", Reason: "x"}})
	list := c.ProgressList()
	var p, q *types.ProgressStatus
	for i := range list {
		switch list[i].Pod {
		case "p":
			p = &list[i]
		case "q":
			q = &list[i]
		}
	}
	if p == nil || p.PeakRate != 40 || p.Latest.RateSamplesPerSec != 10 || p.DropFromPeak != 0.75 {
		t.Fatalf("p=%+v", p)
	}
	if q == nil || q.DropFromPeak != 0 || q.Latest.Status != "unavailable" {
		t.Fatalf("q=%+v", q)
	}
}
