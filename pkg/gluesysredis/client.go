package gluesysredis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Point는 시계열 표본 하나다.
type Point struct {
	TimestampMS int64
	Value       float64
}

// Querier는 Redis 접근을 분리한 읽기 전용 인터페이스다. 시험은 가짜 구현을 쓴다.
type Querier interface {
	// TSRange는 [fromMS, toMS] 구간의 표본을 돌려준다(키 이름으로만 고른다. 라벨 필터 금지).
	TSRange(ctx context.Context, key string, fromMS, toMS int64) ([]Point, error)
	// JSONGet은 ReJSON 문서를 그대로 돌려준다. 키가 없으면 빈 문자열, 오류 아님.
	JSONGet(ctx context.Context, key string) (string, error)
	// ServerTime은 Redis 서버 시계다(NTP 와의 차이를 사유에 적을 때만 쓴다).
	ServerTime(ctx context.Context) (time.Time, error)
	Close() error
}

// Config는 연결 설정이다. Password 는 Secret→env 로 들어오며 어디에도 출력하지 않는다.
type Config struct {
	Addr     string
	DB       int
	Password string
	Timeout  time.Duration
}

// client는 Querier의 Redis 구현이다.
type client struct {
	cfg  Config
	conn *conn
}

// Dial은 연결하고 (비밀번호가 있으면) AUTH, 그리고 SELECT 까지 마친다.
// 오류 메시지에는 주소만 넣는다. 비밀번호는 절대 넣지 않는다.
func Dial(ctx context.Context, cfg Config) (Querier, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("GLUESYS_REDIS_ADDR 미설정")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	d := net.Dialer{Timeout: cfg.Timeout}
	nc, err := d.DialContext(ctx, "tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("글루시스 Redis(%s) 접속 실패", cfg.Addr)
	}
	_ = nc.SetDeadline(time.Now().Add(cfg.Timeout))
	c := &client{cfg: cfg, conn: newConn(nc)}
	if cfg.Password != "" {
		if _, err := c.conn.do("AUTH", cfg.Password); err != nil {
			_ = c.Close()
			// err 에 서버가 비밀번호를 되돌려주는 경우는 없지만, 그래도 원문을 싣지 않는다.
			return nil, fmt.Errorf("글루시스 Redis(%s) 인증 실패", cfg.Addr)
		}
	}
	if cfg.DB > 0 {
		if _, err := c.conn.do("SELECT", strconv.Itoa(cfg.DB)); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("글루시스 Redis(%s) DB %d 선택 실패", cfg.Addr, cfg.DB)
		}
	}
	return c, nil
}

func (c *client) deadline(ctx context.Context) {
	t := time.Now().Add(c.cfg.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(t) {
		t = d
	}
	if nc, ok := c.conn.w.(net.Conn); ok {
		_ = nc.SetDeadline(t)
	}
}

func (c *client) TSRange(ctx context.Context, key string, fromMS, toMS int64) ([]Point, error) {
	c.deadline(ctx)
	v, err := c.conn.do("TS.RANGE", key, strconv.FormatInt(fromMS, 10), strconv.FormatInt(toMS, 10))
	if err != nil {
		return nil, err
	}
	out := make([]Point, 0, len(v.Array))
	for _, s := range v.Array {
		if len(s.Array) != 2 {
			continue
		}
		f, err := strconv.ParseFloat(s.Array[1].Str, 64)
		if err != nil {
			continue
		}
		out = append(out, Point{TimestampMS: s.Array[0].Int, Value: f})
	}
	return out, nil
}

func (c *client) JSONGet(ctx context.Context, key string) (string, error) {
	c.deadline(ctx)
	v, err := c.conn.do("JSON.GET", key)
	if err != nil {
		return "", err
	}
	if v.Null {
		return "", nil
	}
	return v.Str, nil
}

func (c *client) ServerTime(ctx context.Context) (time.Time, error) {
	c.deadline(ctx)
	v, err := c.conn.do("TIME")
	if err != nil {
		return time.Time{}, err
	}
	if len(v.Array) != 2 {
		return time.Time{}, errors.New("TIME 응답 형식 오류")
	}
	sec, err1 := strconv.ParseInt(v.Array[0].Str, 10, 64)
	usec, err2 := strconv.ParseInt(v.Array[1].Str, 10, 64)
	if err1 != nil || err2 != nil {
		return time.Time{}, errors.New("TIME 값 해석 실패")
	}
	return time.Unix(sec, usec*1000).UTC(), nil
}

func (c *client) Close() error { return c.conn.Close() }
