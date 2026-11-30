// Package gluesysredis는 글루시스가 Redis(RedisTimeSeries + ReJSON)로 내보내는
// 스토리지 Metric 을 읽기 전용으로 가져온다. 쓰기 명령은 만들지 않는다.
//
// 외부 Redis 라이브러리를 들이지 않고 필요한 명령(AUTH/SELECT/TIME/TS.RANGE/JSON.GET)만
// RESP 로 직접 주고받는다. 공용 패키지 버전을 바꾸지 않기 위해서다.
package gluesysredis

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Value는 RESP 응답 한 개다.
type Value struct {
	Str   string
	Int   int64
	Array []Value
	Null  bool
}

// EncodeCommand는 인자들을 RESP bulk string 배열로 만든다.
func EncodeCommand(args ...string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return []byte(b.String())
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// Decode는 RESP 응답 하나를 읽는다. 오류 응답(-ERR …)은 Go error 로 돌려준다.
func Decode(r *bufio.Reader) (Value, error) {
	line, err := readLine(r)
	if err != nil {
		return Value{}, err
	}
	if line == "" {
		return Value{}, errors.New("redis: 빈 응답 줄")
	}
	body := line[1:]
	switch line[0] {
	case '+':
		return Value{Str: body}, nil
	case '-':
		return Value{}, fmt.Errorf("redis: %s", body)
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("redis: 정수 응답 해석 실패")
		}
		return Value{Int: n}, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return Value{}, fmt.Errorf("redis: bulk 길이 해석 실패")
		}
		if n < 0 {
			return Value{Null: true}, nil
		}
		buf := make([]byte, n+2) // 값 + CRLF
		if _, err := io.ReadFull(r, buf); err != nil {
			return Value{}, err
		}
		return Value{Str: string(buf[:n])}, nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return Value{}, fmt.Errorf("redis: 배열 길이 해석 실패")
		}
		if n < 0 {
			return Value{Null: true}, nil
		}
		out := Value{Array: make([]Value, 0, n)}
		for i := 0; i < n; i++ {
			v, err := Decode(r)
			if err != nil {
				return Value{}, err
			}
			out.Array = append(out.Array, v)
		}
		return out, nil
	default:
		return Value{}, fmt.Errorf("redis: 알 수 없는 응답 종류 %q", line[0])
	}
}

// conn은 하나의 연결에서 명령을 주고받는다. 동시 사용은 하지 않는다(사이드카는 한 주기에 한 번 읽는다).
type conn struct {
	w io.Writer
	r *bufio.Reader
	c io.Closer
}

func newConn(rw io.ReadWriter) *conn {
	c := &conn{w: rw, r: bufio.NewReader(rw)}
	if cl, ok := rw.(io.Closer); ok {
		c.c = cl
	}
	return c
}

func (c *conn) do(args ...string) (Value, error) {
	if _, err := c.w.Write(EncodeCommand(args...)); err != nil {
		return Value{}, err
	}
	return Decode(c.r)
}

func (c *conn) Close() error {
	if c.c == nil {
		return nil
	}
	return c.c.Close()
}
