package ketiinfo

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer는 RESP 를 말하는 최소 서버다(실제 Redis 없이 명령을 기록·응답).
type fakeServer struct {
	ln   net.Listener
	mu   sync.Mutex
	cmds []string
	// replies 는 명령 이름(대문자) → 응답 바이트. 없으면 +OK.
	replies map[string]string
	// authFail 이 true 면 AUTH 에 오류를 돌려준다.
	authFail bool
	wg       sync.WaitGroup
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{ln: ln, replies: map[string]string{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); s.wg.Wait() })
	return s
}

func (s *fakeServer) addr() string { return s.ln.Addr().String() }

func (s *fakeServer) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		v, err := decode(r)
		if err != nil {
			return
		}
		var args []string
		for _, a := range v.array {
			args = append(args, a.str)
		}
		if len(args) == 0 {
			return
		}
		name := strings.ToUpper(args[0])
		s.mu.Lock()
		// 비밀번호는 기록하지 않는다(AUTH 는 인자 수만 남긴다).
		if name == "AUTH" {
			s.cmds = append(s.cmds, fmt.Sprintf("AUTH <%d args>", len(args)-1))
		} else {
			s.cmds = append(s.cmds, strings.Join(args, " "))
		}
		s.mu.Unlock()
		switch {
		case name == "AUTH" && s.authFail:
			_, _ = conn.Write([]byte("-WRONGPASS invalid username-password pair\r\n"))
		case s.replies[name] != "":
			_, _ = conn.Write([]byte(s.replies[name]))
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func (s *fakeServer) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func (s *fakeServer) sawPrefix(p string) bool {
	for _, c := range s.recorded() {
		if strings.HasPrefix(c, p) {
			return true
		}
	}
	return false
}

func dialFake(t *testing.T, s *fakeServer, user, pass string) *Client {
	t.Helper()
	c, err := Dial(context.Background(), Config{Addr: s.addr(), User: user, Password: pass, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestAuthSendsUserAndPassword(t *testing.T) {
	s := newFakeServer(t)
	dialFake(t, s, "keti-writer", "pw")
	if !s.sawPrefix("AUTH <2 args>") {
		t.Fatalf("AUTH user pass 형식이 아니다: %v", s.recorded())
	}
	// 사용자 없이 비밀번호만 주면 인자 1개.
	s2 := newFakeServer(t)
	dialFake(t, s2, "", "pw")
	if !s2.sawPrefix("AUTH <1 args>") {
		t.Fatalf("AUTH pass 형식이 아니다: %v", s2.recorded())
	}
	// 비밀번호가 없으면 AUTH 를 보내지 않는다.
	s3 := newFakeServer(t)
	dialFake(t, s3, "", "")
	if s3.sawPrefix("AUTH") {
		t.Fatalf("비밀번호가 없는데 AUTH 를 보냈다: %v", s3.recorded())
	}
}

func TestAuthFailureIsErrorWithoutSecret(t *testing.T) {
	s := newFakeServer(t)
	s.authFail = true
	_, err := Dial(context.Background(), Config{Addr: s.addr(), User: "keti-writer", Password: "pw", Timeout: time.Second})
	if err == nil {
		t.Fatal("인증 실패는 오류여야 한다")
	}
	if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "keti-writer") {
		t.Fatalf("오류 메시지에 계정 정보가 들어갔다: %v", err)
	}
}

func TestHSetFieldsAreSortedAndComplete(t *testing.T) {
	s := newFakeServer(t)
	c := dialFake(t, s, "keti-writer", "pw")
	err := c.HSet(context.Background(), "keti:dataset:pv-1", map[string]string{
		"namespace": "ns", "pvc": "p", "pv_name": "pv-1", "lustre_path": "/clstvol/k8s/ns/pv-1", "updated_at": "2026-11-25T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "HSET keti:dataset:pv-1 lustre_path /clstvol/k8s/ns/pv-1 namespace ns pv_name pv-1 pvc p updated_at 2026-11-25T00:00:00Z"
	if !s.sawPrefix(want) {
		t.Fatalf("HSET 명령이 다르다\n got=%v\nwant=%s", s.recorded(), want)
	}
	// 빈 필드 맵은 명령을 보내지 않는다.
	before := len(s.recorded())
	if err := c.HSet(context.Background(), "k", nil); err != nil {
		t.Fatal(err)
	}
	if len(s.recorded()) != before {
		t.Fatal("빈 HSET 을 보냈다")
	}
}

func TestZAddZRemDelExpire(t *testing.T) {
	s := newFakeServer(t)
	s.replies["EXPIRE"] = ":1\r\n"
	s.replies["DEL"] = ":1\r\n"
	s.replies["ZADD"] = ":1\r\n"
	s.replies["ZREM"] = ":1\r\n"
	c := dialFake(t, s, "keti-writer", "pw")
	ctx := context.Background()
	if err := c.ZAdd(ctx, "keti:index:datasets", 1795000000, "pv-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.ZRem(ctx, "keti:index:datasets", "pv-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Del(ctx, "keti:dataset:pv-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Expire(ctx, "keti:stage:keti-tr-1", 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ZADD keti:index:datasets 1795000000 pv-1",
		"ZREM keti:index:datasets pv-1",
		"DEL keti:dataset:pv-1",
		"EXPIRE keti:stage:keti-tr-1 2592000",
	} {
		if !s.sawPrefix(want) {
			t.Fatalf("%q 가 없다: %v", want, s.recorded())
		}
	}
	// 0 이하 TTL 은 보내지 않는다.
	before := len(s.recorded())
	if err := c.Expire(ctx, "k", 0); err != nil {
		t.Fatal(err)
	}
	if len(s.recorded()) != before {
		t.Fatal("TTL 0 으로 EXPIRE 를 보냈다")
	}
}

func TestZRangeAndZRemRangeByScore(t *testing.T) {
	s := newFakeServer(t)
	s.replies["ZRANGE"] = "*2\r\n$4\r\npv-1\r\n$4\r\npv-2\r\n"
	s.replies["ZREMRANGEBYSCORE"] = ":3\r\n"
	c := dialFake(t, s, "keti-writer", "pw")
	got, err := c.ZRange(context.Background(), "keti:index:datasets")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "pv-1" || got[1] != "pv-2" {
		t.Fatalf("ZRANGE = %v", got)
	}
	n, err := c.ZRemRangeByScore(context.Background(), "keti:index:stages", "-inf", "1795000000")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("ZREMRANGEBYSCORE = %d, want 3", n)
	}
	if !s.sawPrefix("ZREMRANGEBYSCORE keti:index:stages -inf 1795000000") {
		t.Fatalf("명령이 다르다: %v", s.recorded())
	}
}

// 권한 없음(NOPERM) 같은 오류 응답은 Go error 로 올라온다.
func TestServerErrorBecomesError(t *testing.T) {
	s := newFakeServer(t)
	s.replies["HSET"] = "-NOPERM this user has no permissions to run the 'hset' command\r\n"
	c := dialFake(t, s, "gluesys-reader", "pw")
	err := c.HSet(context.Background(), "keti:dataset:pv-1", map[string]string{"a": "b"})
	if err == nil {
		t.Fatal("NOPERM 은 오류여야 한다")
	}
	if !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("오류에 NOPERM 이 없다: %v", err)
	}
}

func TestPingAndAddrMissing(t *testing.T) {
	s := newFakeServer(t)
	s.replies["PING"] = "+PONG\r\n"
	c := dialFake(t, s, "", "")
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(context.Background(), Config{}); err == nil {
		t.Fatal("주소가 없으면 오류여야 한다")
	}
}
