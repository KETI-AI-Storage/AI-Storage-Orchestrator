package ioobserve

import (
	"strings"
	"testing"
	"time"
)

func TestGluesysOptionsDefaultOff(t *testing.T) {
	o := GluesysOptionsFromEnv(func(string) string { return "" })
	if o.Enabled {
		t.Fatal("기본값은 off 여야 한다")
	}
	if o.Active() {
		t.Fatal("off 면 Active 가 아니다")
	}
	if o.DB != 1 {
		t.Fatalf("DB 기본값 = %d, want 1", o.DB)
	}
	if o.Timeout != 3*time.Second || o.RereadLookback != 10*time.Minute || o.EventMax != 20000 {
		t.Fatalf("기본값이 다르다: %+v", o)
	}
	if len(o.Tiers) != 2 || o.Tiers[0] != "NVMe" || o.Tiers[1] != "HDD" {
		t.Fatalf("티어 기본값 = %v", o.Tiers)
	}
}

func TestGluesysOptionsFromEnv(t *testing.T) {
	env := map[string]string{
		"GLUESYS_METRICS_ENABLED": "true",
		"GLUESYS_REDIS_ADDR":      "10.1.2.3:6379",
		"GLUESYS_REDIS_DB":        "2",
		"GLUESYS_REDIS_PASSWORD":  "dummy-not-a-real-secret",
		"GLUESYS_TIMEOUT":         "5s",
		"GLUESYS_REREAD_LOOKBACK": "15m",
		"GLUESYS_EVENT_MAX":       "100",
		"GLUESYS_TIERS":           "NVMe, HDD , ",
	}
	o := GluesysOptionsFromEnv(func(k string) string { return env[k] })
	if !o.Enabled || !o.Active() {
		t.Fatalf("on 이어야 한다: %+v", o)
	}
	if o.Addr != "10.1.2.3:6379" || o.DB != 2 || o.Timeout != 5*time.Second {
		t.Fatalf("파싱 실패: %+v", o)
	}
	if o.RereadLookback != 15*time.Minute || o.EventMax != 100 {
		t.Fatalf("파싱 실패: %+v", o)
	}
	if len(o.Tiers) != 2 || o.Tiers[0] != "NVMe" || o.Tiers[1] != "HDD" {
		t.Fatalf("티어 파싱 실패: %v", o.Tiers)
	}
	if o.Password != "dummy-not-a-real-secret" {
		t.Fatal("비밀번호를 읽지 못했다")
	}
}

// 주소가 없으면 켜도 동작하지 않는다(접속 시도 없음).
func TestGluesysOptionsEnabledWithoutAddrIsInactive(t *testing.T) {
	o := GluesysOptionsFromEnv(func(k string) string {
		if k == "GLUESYS_METRICS_ENABLED" {
			return "true"
		}
		return ""
	})
	if o.Active() {
		t.Fatal("주소가 없으면 Active 가 아니어야 한다")
	}
}

// 비밀번호는 어떤 출력에도 들어가지 않는다.
func TestGluesysOptionsStringMasksPassword(t *testing.T) {
	o := GluesysOptions{Enabled: true, Addr: "10.1.2.3:6379", DB: 1, Password: "dummy-not-a-real-secret", Timeout: time.Second}
	s := o.String()
	if strings.Contains(s, "dummy-not-a-real-secret") {
		t.Fatalf("비밀번호가 노출됐다: %q", s)
	}
	if !strings.Contains(s, "password=set") {
		t.Fatalf("비밀번호 설정 여부 표시가 없다: %q", s)
	}
	o.Password = ""
	if !strings.Contains(o.String(), "password=unset") {
		t.Fatalf("미설정 표시가 없다: %q", o.String())
	}
}

// 연동이 꺼져 있으면 사이드카는 Reader 를 만들지 않는다(Redis 에 접속조차 하지 않는다).
func TestSidecarGluesysReaderNilWhenOff(t *testing.T) {
	c := SidecarConfig{}
	if r := c.newGluesysReader(); r != nil {
		t.Fatal("off 인데 Reader 를 만들었다")
	}
	c.Gluesys = GluesysOptions{Enabled: true}
	if r := c.newGluesysReader(); r != nil {
		t.Fatal("주소가 없는데 Reader 를 만들었다")
	}
	c.Gluesys = GluesysOptions{Enabled: true, Addr: "10.1.2.3:6379", DB: 1, Timeout: time.Second}
	if r := c.newGluesysReader(); r == nil {
		t.Fatal("on 인데 Reader 가 없다")
	}
}
