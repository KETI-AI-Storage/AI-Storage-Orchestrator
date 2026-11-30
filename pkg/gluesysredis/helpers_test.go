package gluesysredis

import (
	"context"
	"fmt"
	"io"
	"time"
)

// fakeConn은 RESP fixture 바이트를 읽고 보낸 명령을 기록한다(실제 Redis 불필요).
type fakeConn struct {
	Reader io.Reader
	Writer io.Writer
}

func (f *fakeConn) Read(p []byte) (int, error)  { return f.Reader.Read(p) }
func (f *fakeConn) Write(p []byte) (int, error) { return f.Writer.Write(p) }

// fakeQuerier는 키별 시계열·JSON 문서를 들고 있는 가짜 구현이다.
type fakeQuerier struct {
	Series map[string][]Point
	Docs   map[string]string
	Now    time.Time
	// Fail 에 있는 키를 질의하면 오류를 돌려준다(부분 실패 시험).
	Fail map[string]bool
	// FailAll 이 true 면 모든 질의가 실패한다(Redis 장애 시험).
	FailAll bool
	// Calls 는 질의한 키를 순서대로 기록한다(이중 합산·불필요 질의 확인).
	Calls []string
	// TimeFail 이 true 면 ServerTime 만 실패한다(시계 보정 불가 시험).
	TimeFail bool
	// TimeCalls 는 ServerTime 호출 수다(매 조회마다 다시 재는지 확인).
	TimeCalls int
}

func (q *fakeQuerier) TSRange(_ context.Context, key string, fromMS, toMS int64) ([]Point, error) {
	q.Calls = append(q.Calls, "TS.RANGE "+key)
	if q.FailAll || q.Fail[key] {
		return nil, fmt.Errorf("연결 거부")
	}
	var out []Point
	for _, p := range q.Series[key] {
		if p.TimestampMS >= fromMS && p.TimestampMS <= toMS {
			out = append(out, p)
		}
	}
	return out, nil
}

func (q *fakeQuerier) JSONGet(_ context.Context, key string) (string, error) {
	q.Calls = append(q.Calls, "JSON.GET "+key)
	if q.FailAll || q.Fail[key] {
		return "", fmt.Errorf("연결 거부")
	}
	doc, ok := q.Docs[key]
	if !ok {
		return "", nil
	}
	return doc, nil
}

func (q *fakeQuerier) ServerTime(_ context.Context) (time.Time, error) {
	q.TimeCalls++
	if q.FailAll || q.TimeFail {
		return time.Time{}, fmt.Errorf("연결 거부")
	}
	if q.Now.IsZero() {
		return time.Time{}, fmt.Errorf("시계 없음")
	}
	return q.Now, nil
}

func (q *fakeQuerier) Close() error { return nil }

func (q *fakeQuerier) called(want string) bool {
	for _, c := range q.Calls {
		if c == want {
			return true
		}
	}
	return false
}

var errDialTest = fmt.Errorf("글루시스 Redis(10.0.0.1:6379) 접속 실패")

// countingQuerier는 Close 호출 수를 센다.
type countingQuerier struct {
	*fakeQuerier
	closed *int
}

func (c *countingQuerier) Close() error { *c.closed++; return nil }
