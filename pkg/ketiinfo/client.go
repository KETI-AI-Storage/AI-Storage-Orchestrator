package ketiinfo

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Config는 KETI 정보 Redis 접속 설정이다. Password 는 Secret→env 로 들어오며 어디에도 출력하지 않는다.
type Config struct {
	Addr     string
	User     string
	Password string
	Timeout  time.Duration
}

// Writer는 기록기가 쓰는 Redis 연산이다. 시험은 가짜 구현을 쓴다.
type Writer interface {
	Ping(ctx context.Context) error
	HSet(ctx context.Context, key string, fields map[string]string) error
	Del(ctx context.Context, keys ...string) error
	ZAdd(ctx context.Context, key string, score int64, member string) error
	ZRem(ctx context.Context, key string, members ...string) error
	Expire(ctx context.Context, key string, ttl time.Duration) error
	ZRange(ctx context.Context, key string) ([]string, error)
	ZRemRangeByScore(ctx context.Context, key, min, max string) (int64, error)
	Close() error
}

// Client는 Writer 의 Redis 구현이다. 동시 사용하지 않는다(기록기는 한 주기에 하나의 연결을 쓴다).
type Client struct {
	cfg  Config
	conn net.Conn
	r    *bufio.Reader
}

// Dial은 연결하고 (사용자·비밀번호가 있으면) AUTH 까지 마친다.
// 오류 메시지에는 주소만 넣는다. 비밀번호·사용자 비밀은 넣지 않는다.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("KETI_INFO_REDIS_ADDR 미설정")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	d := net.Dialer{Timeout: cfg.Timeout}
	nc, err := d.DialContext(ctx, "tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("KETI 정보 Redis(%s) 접속 실패", cfg.Addr)
	}
	c := &Client{cfg: cfg, conn: nc, r: bufio.NewReader(nc)}
	if cfg.Password != "" {
		args := []string{"AUTH"}
		if strings.TrimSpace(cfg.User) != "" {
			args = append(args, cfg.User)
		}
		args = append(args, cfg.Password)
		if _, err := c.do(ctx, args...); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("KETI 정보 Redis(%s) 인증 실패", cfg.Addr)
		}
	}
	return c, nil
}

func (c *Client) do(ctx context.Context, args ...string) (reply, error) {
	t := time.Now().Add(c.cfg.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(t) {
		t = d
	}
	_ = c.conn.SetDeadline(t)
	if _, err := c.conn.Write(encodeCommand(args...)); err != nil {
		return reply{}, err
	}
	return decode(c.r)
}

// Ping은 연결 확인이다.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.do(ctx, "PING")
	return err
}

// HSet은 해시 필드를 쓴다. 필드 순서는 이름순으로 고정한다(명령이 결정적이어야 시험·로그가 안정적이다).
func (c *Client) HSet(ctx context.Context, key string, fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	args := []string{"HSET", key}
	for _, n := range names {
		args = append(args, n, fields[n])
	}
	_, err := c.do(ctx, args...)
	return err
}

// Del은 키를 지운다.
func (c *Client) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := c.do(ctx, append([]string{"DEL"}, keys...)...)
	return err
}

// ZAdd는 색인에 (점수, 멤버)를 넣는다.
func (c *Client) ZAdd(ctx context.Context, key string, score int64, member string) error {
	_, err := c.do(ctx, "ZADD", key, strconv.FormatInt(score, 10), member)
	return err
}

// ZRem은 색인에서 멤버를 뺀다.
func (c *Client) ZRem(ctx context.Context, key string, members ...string) error {
	if len(members) == 0 {
		return nil
	}
	_, err := c.do(ctx, append([]string{"ZREM", key}, members...)...)
	return err
}

// Expire는 키 만료를 설정한다.
func (c *Client) Expire(ctx context.Context, key string, ttl time.Duration) error {
	secs := int64(ttl / time.Second)
	if secs <= 0 {
		return nil
	}
	_, err := c.do(ctx, "EXPIRE", key, strconv.FormatInt(secs, 10))
	return err
}

// ZRange는 색인의 멤버를 점수 순으로 모두 돌려준다.
func (c *Client) ZRange(ctx context.Context, key string) ([]string, error) {
	v, err := c.do(ctx, "ZRANGE", key, "0", "-1")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(v.array))
	for _, m := range v.array {
		out = append(out, m.str)
	}
	return out, nil
}

// ZRemRangeByScore는 점수 범위의 멤버를 지운다(오래된 색인 정리).
func (c *Client) ZRemRangeByScore(ctx context.Context, key, min, max string) (int64, error) {
	v, err := c.do(ctx, "ZREMRANGEBYSCORE", key, min, max)
	if err != nil {
		return 0, err
	}
	return v.num, nil
}

// Close는 연결을 닫는다.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// HGetAll은 해시 전체를 돌려준다(통합 확인·운영 점검용. 기록기 본 경로는 쓰지 않는다).
func (c *Client) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	v, err := c.do(ctx, "HGETALL", key)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i := 0; i+1 < len(v.array); i += 2 {
		out[v.array[i].str] = v.array[i+1].str
	}
	return out, nil
}
