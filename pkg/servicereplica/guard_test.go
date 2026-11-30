// Package servicereplica는 최소 복제본 축소 가드를 시험한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
package servicereplica

import "testing"

func TestScaleDownOffUnlessConfigured(t *testing.T) {
	why, ok := AllowScaleDown(func(string) string { return "" }, 3, 1)
	if !ok || why != "" {
		t.Fatalf("unset must allow: %q %v", why, ok)
	}
	why, ok = AllowScaleDown(func(k string) string {
		if k == EnvMinAvailable {
			return "2"
		}
		return ""
	}, 3, 1)
	if ok || why == "" {
		t.Fatalf("below min must be refused: %q %v", why, ok)
	}
	_, ok = AllowScaleDown(func(k string) string {
		if k == EnvMinAvailable {
			return "2"
		}
		return ""
	}, 3, 2)
	if !ok {
		t.Fatal("staying at min must be allowed")
	}
}
