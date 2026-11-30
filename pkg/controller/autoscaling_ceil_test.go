package controller

import "testing"

// v2.13: 원하는 복제 수는 Kubernetes HPA와 같이 ceil(current × util/target)이고, 비율이 1±0.1 안이면 그대로 둔다.
// 예전 int32 절삭은 1개 복제가 요청 대비 100%(목표 80%)여도 int(1.25)=1 이라 확장하지 않았다.
func TestScaleRatioCeilWithTolerance(t *testing.T) {
	cases := []struct {
		cur          int32
		util, target float64
		want         int32
	}{
		{1, 100, 80, 2},  // 1.25 → 2 (절삭이면 1)
		{1, 85, 80, 1},   // 1.0625: 허용 범위 안
		{4, 30, 80, 2},   // 1.5 → 2 (축소)
		{3, 200, 80, 8},  // 7.5 → 8
		{2, 72.5, 80, 2}, // 0.906: 허용 범위 안
	}
	for _, c := range cases {
		if got := scaleByRatio(c.cur, c.util, c.target); got != c.want {
			t.Fatalf("scaleByRatio(%d, %.1f, %.1f) = %d, want %d", c.cur, c.util, c.target, got, c.want)
		}
	}
}
