// Package ketiinfo는 KETI 가 운영하는 별도 Redis 에 글루시스가 요청한 정보를 기록한다
// (데이터셋 PVC ↔ Lustre 경로, 워크플로 단계 시작·종료).
//
// 글루시스 Redis 와는 다른 인스턴스다. 글루시스 Redis 에는 **쓰지 않는다**(읽기 전용 pkg/gluesysredis).
// 두 경로를 섞지 않기 위해 RESP 처리도 여기서 따로 둔다(읽기 전용 패키지에 쓰기 명령을 넣지 않는다).
package ketiinfo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// reply는 RESP 응답 하나다.
type reply struct {
	str   string
	num   int64
	array []reply
	null  bool
}

// encodeCommand는 인자들을 RESP bulk string 배열로 만든다.
func encodeCommand(args ...string) []byte {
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

// decode는 RESP 응답 하나를 읽는다. 오류 응답(-ERR …, -NOPERM …)은 Go error 로 돌려준다.
func decode(r *bufio.Reader) (reply, error) {
	line, err := readLine(r)
	if err != nil {
		return reply{}, err
	}
	if line == "" {
		return reply{}, errors.New("redis: 빈 응답 줄")
	}
	body := line[1:]
	switch line[0] {
	case '+':
		return reply{str: body}, nil
	case '-':
		return reply{}, fmt.Errorf("redis: %s", body)
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return reply{}, errors.New("redis: 정수 응답 해석 실패")
		}
		return reply{num: n}, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return reply{}, errors.New("redis: bulk 길이 해석 실패")
		}
		if n < 0 {
			return reply{null: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return reply{}, err
		}
		return reply{str: string(buf[:n])}, nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return reply{}, errors.New("redis: 배열 길이 해석 실패")
		}
		if n < 0 {
			return reply{null: true}, nil
		}
		out := reply{array: make([]reply, 0, n)}
		for i := 0; i < n; i++ {
			v, err := decode(r)
			if err != nil {
				return reply{}, err
			}
			out.array = append(out.array, v)
		}
		return out, nil
	default:
		return reply{}, fmt.Errorf("redis: 알 수 없는 응답 종류 %q", line[0])
	}
}
