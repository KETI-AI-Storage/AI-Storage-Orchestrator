package tier

import "sync/atomic"

// 설정 API(INT-07)로 계층 매핑이 바뀌면 재시작 없이 이 값이 교체된다(metrics.Live 와 같은 방식).
var live atomic.Pointer[Mapping]

// StoreLive 는 새 매핑을 공개한다(검증을 통과한 본문만 넣는다).
func StoreLive(m *Mapping) {
	if m == nil {
		return
	}
	c := *m
	live.Store(&c)
}

// Live 는 마지막으로 공개된 매핑이다. 없으면 nil(기동 시 값을 쓰라는 뜻).
func Live() *Mapping { return live.Load() }
