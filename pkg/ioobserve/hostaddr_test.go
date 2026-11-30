// Package ioobserve의 호스트 주소 테스트는 hostNetwork 없이 호스트 네트워크 네임스페이스 주소를 읽는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package ioobserve

import (
	"os"
	"path/filepath"
	"testing"
)

const fibTrie = `Main:
  +-- 0.0.0.0/0 3 0 5
     |-- 0.0.0.0
        /0 universe UNICAST
     +-- 10.0.4.0/24 2 0 2
        |-- 10.0.4.0
           /24 link UNICAST
        |-- 10.0.4.80
           /32 host LOCAL
        |-- 10.0.4.255
           /32 link BROADCAST
     |-- 10.244.0.1
        /32 host LOCAL
Local:
  +-- 127.0.0.0/8 2 0 2
     |-- 127.0.0.1
        /32 host LOCAL
`

const ifInet6 = "fe80000000000000021b21fffe3a8b2c 02 40 20 80     eno1\n00000000000000000000000000000001 01 80 10 80       lo\n"

// TestHostAddrsFromProc는 /proc/1/net(호스트 netns)의 LOCAL 주소만 읽는지 검증한다.
func TestHostAddrsFromProc(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "1", "net")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fib_trie"), []byte(fibTrie), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "if_inet6"), []byte(ifInet6), 0644); err != nil {
		t.Fatal(err)
	}
	got, src := hostAddrs(root)
	for _, ip := range []string{"10.0.4.80", "10.244.0.1", "127.0.0.1", "fe80::21b:21ff:fe3a:8b2c", "::1"} {
		if !got[ip] {
			t.Fatalf("missing %s in %v", ip, got)
		}
	}
	for _, ip := range []string{"10.0.4.0", "10.0.4.255", "0.0.0.0"} {
		if got[ip] {
			t.Fatalf("non-local %s included", ip)
		}
	}
	if src != filepath.Join(root, "1", "net") {
		t.Fatalf("source = %q", src)
	}
	// 읽을 수 없으면 비어 있는 결과와 사유(호출자는 컨테이너 인터페이스로 폴백).
	empty, src := hostAddrs(t.TempDir())
	if len(empty) != 0 || src != "" {
		t.Fatalf("unreadable = %v %q", empty, src)
	}
}

// TestHostLocalAddrsNoPodFallback는 호스트 주소를 못 읽으면 파드 인터페이스로 폴백하지 않고 사유를 돌려주는지 검증한다.
func TestHostLocalAddrsNoPodFallback(t *testing.T) {
	got, reason := hostLocalAddrs(t.TempDir())
	if len(got) != 0 || reason == "" {
		t.Fatalf("unreadable host netns = %v, %q", got, reason)
	}
}
