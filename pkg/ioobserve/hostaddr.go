// Package ioobserve의 호스트 주소 조회는 hostNetwork 없이(hostPID만으로) 호스트 네트워크 네임스페이스의
// 로컬 주소를 /proc/1/net에서 읽는다. 로컬 NFS export 판정(볼륨 디바이스 귀속)에 쓰인다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package ioobserve

import (
	"bufio"
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// hostAddrs는 <procRoot>/1/net/fib_trie의 LOCAL 주소와 if_inet6 주소를 돌려준다.
// 읽지 못하면 빈 결과와 빈 출처를 돌려준다(호출자가 폴백 결정).
func hostAddrs(procRoot string) (map[string]bool, string) {
	dir := filepath.Join(procRoot, "1", "net")
	out := map[string]bool{}
	ok := false
	if b, err := os.ReadFile(filepath.Join(dir, "fib_trie")); err == nil {
		ok = true
		last := ""
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "|-- ") {
				last = strings.TrimPrefix(line, "|-- ")
				continue
			}
			if strings.HasPrefix(line, "/32 host LOCAL") && net.ParseIP(last) != nil {
				out[last] = true
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "if_inet6")); err == nil {
		ok = true
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			if len(f) == 0 || len(f[0]) != 32 {
				continue
			}
			var buf strings.Builder
			for i := 0; i < 32; i += 4 {
				if i > 0 {
					buf.WriteByte(':')
				}
				buf.WriteString(f[0][i : i+4])
			}
			if ip := net.ParseIP(buf.String()); ip != nil {
				out[ip.String()] = true
			}
		}
	}
	if !ok {
		return out, ""
	}
	return out, dir
}

// hostLocalAddrs는 호스트 netns 주소와, 읽지 못했을 때의 사유를 돌려준다.
// hostNetwork가 없는 배포에서 컨테이너 인터페이스는 파드 IP이므로 폴백하지 않는다(로컬 NFS 판정이 틀어짐).
func hostLocalAddrs(procRoot string) (map[string]bool, string) {
	out, src := hostAddrs(procRoot)
	if src == "" || len(out) == 0 {
		return map[string]bool{}, "호스트 netns 주소(" + filepath.Join(procRoot, "1", "net") + ") 조회 불가 — 로컬 NFS export 판정 불가(hostPID 필요)"
	}
	return out, ""
}
