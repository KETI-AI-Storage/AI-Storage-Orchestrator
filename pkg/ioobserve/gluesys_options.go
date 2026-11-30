package ioobserve

// 글루시스 Redis 연동 설정. 기본값은 off 이며, 꺼져 있으면 Redis 에 접속조차 하지 않는다.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/gluesysredis"
)

// GluesysOptions는 사이드카가 env 로 받는 연동 설정이다.
type GluesysOptions struct {
	Enabled        bool
	Addr           string
	DB             int
	Password       string // Secret→env. 출력·로그·스냅샷에 넣지 않는다.
	Timeout        time.Duration
	RereadLookback time.Duration
	EventMax       int
	Tiers          []string
}

// Active는 실제로 질의할 상태인지다(켜져 있고 주소가 있어야 한다).
func (o GluesysOptions) Active() bool {
	return o.Enabled && strings.TrimSpace(o.Addr) != ""
}

// String은 로그용 표현이다. 비밀번호는 설정 여부만 남긴다.
func (o GluesysOptions) String() string {
	pw := "unset"
	if o.Password != "" {
		pw = "set"
	}
	return fmt.Sprintf("enabled=%v addr=%s db=%d password=%s timeout=%s lookback=%s event_max=%d tiers=%s",
		o.Enabled, o.Addr, o.DB, pw, o.Timeout, o.RereadLookback, o.EventMax, strings.Join(o.Tiers, ","))
}

func envDuration(get func(string) string, key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

func envInt(get func(string) string, key string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(get(key))); err == nil && n > 0 {
		return n
	}
	return def
}

// GluesysOptionsFromEnv는 env 에서 설정을 읽는다. 알 수 없는 값은 기본값으로 둔다(시작 실패로 만들지 않는다).
func GluesysOptionsFromEnv(get func(string) string) GluesysOptions {
	o := GluesysOptions{
		Enabled:        strings.EqualFold(strings.TrimSpace(get("GLUESYS_METRICS_ENABLED")), "true"),
		Addr:           strings.TrimSpace(get("GLUESYS_REDIS_ADDR")),
		DB:             envInt(get, "GLUESYS_REDIS_DB", 1),
		Password:       get("GLUESYS_REDIS_PASSWORD"),
		Timeout:        envDuration(get, "GLUESYS_TIMEOUT", 3*time.Second),
		RereadLookback: envDuration(get, "GLUESYS_REREAD_LOOKBACK", 10*time.Minute),
		EventMax:       envInt(get, "GLUESYS_EVENT_MAX", 20000),
	}
	for _, t := range strings.Split(get("GLUESYS_TIERS"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			o.Tiers = append(o.Tiers, t)
		}
	}
	if len(o.Tiers) == 0 {
		o.Tiers = []string{"NVMe", "HDD"}
	}
	return o
}

// newGluesysReader는 연동이 켜져 있을 때만 Reader 를 만든다. 연결은 주기마다 열고 닫는다.
func (c SidecarConfig) newGluesysReader() *gluesysredis.Reader {
	if !c.Gluesys.Active() {
		return nil
	}
	cfg := gluesysredis.Config{Addr: c.Gluesys.Addr, DB: c.Gluesys.DB, Password: c.Gluesys.Password, Timeout: c.Gluesys.Timeout}
	return gluesysredis.NewDialReader(func(ctx context.Context) (gluesysredis.Querier, error) {
		return gluesysredis.Dial(ctx, cfg)
	}, gluesysredis.ReaderConfig{Tiers: c.Gluesys.Tiers, RereadLookback: c.Gluesys.RereadLookback, EventMax: c.Gluesys.EventMax})
}
