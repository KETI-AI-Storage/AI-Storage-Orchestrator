// Package completionguard는 완료형 경계 가드를 시험한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
package completionguard

import "testing"

func TestCompletionBoundaryOffByDefault(t *testing.T) {
	ok, why := AllowMigration(func(string) string { return "" }, "completion", "running")
	if !ok || why != "" {
		t.Fatalf("off: %v %q", ok, why)
	}
	ok, why = AllowMigration(func(k string) string {
		if k == Env {
			return "true"
		}
		return ""
	}, "completion", "running")
	if ok {
		t.Fatal("mid-step completion move must be refused")
	}
	ok, _ = AllowMigration(func(k string) string {
		if k == Env {
			return "true"
		}
		return ""
	}, "completion", "checkpoint-write")
	if !ok {
		t.Fatal("checkpoint write is a boundary")
	}
	if Form(map[string]string{"workload.keti.io/execution-form": "completion"}) != "completion" {
		t.Fatal("form annotation")
	}
}
