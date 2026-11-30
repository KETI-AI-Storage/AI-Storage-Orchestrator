package metrics

import "sync/atomic"

// 설정 API(INT-07)로 판별 규칙이 바뀌면 재시작 없이 이 값이 교체된다.
// 읽는 쪽은 Live() 로 그 시점의 규칙 1개(불변 스냅샷)를 받는다 — 교체는 포인터 1개를 바꾸는 것이므로
// 읽는 중에 내용이 반쯤 바뀌는 일은 없다.
var live atomic.Pointer[InefficiencyRules]

// StoreLive 는 새 규칙을 공개한다(검증을 통과한 본문만 넣는다).
func StoreLive(r *InefficiencyRules) {
	if r == nil {
		return
	}
	c := *r
	live.Store(&c)
}

// Live 는 마지막으로 공개된 규칙이다. 한 번도 공개되지 않았으면 nil(기동 시 값을 쓰라는 뜻).
func Live() *InefficiencyRules { return live.Load() }
