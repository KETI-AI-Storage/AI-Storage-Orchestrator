// Package checkpointseq는 체크포인트 쓰기 순서를 시험한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
package checkpointseq

import (
	"reflect"
	"testing"
)

func TestSequenceStaysIdleUnlessMockWrite(t *testing.T) {
	steps, cap, status := Sequence("", true, 10, 2)
	if steps != nil || cap != 10 || status != "" {
		t.Fatalf("off: %v %d %q", steps, cap, status)
	}
	steps, cap, status = Sequence("gluesys", true, 10, 2)
	if steps != nil || cap != 10 || status != "글루시스 대기" {
		t.Fatalf("gluesys must not move data: %v %d %q", steps, cap, status)
	}
	steps, cap, status = Sequence("mock", true, 10, 2)
	want := []string{"predict-write", "spread-load", "lower-move-cap", "demote-previous-checkpoint"}
	if !reflect.DeepEqual(steps, want) || cap != 2 || status != "mock" {
		t.Fatalf("mock: %v %d %q", steps, cap, status)
	}
	if _, _, status = Sequence("mock", true, 10, 10); status == "" {
		t.Fatal("a cap that is not lower must be rejected")
	}
	ok, status := Admit("mock", true, 1, 3, 1)
	if ok || status == "" {
		t.Fatalf("at the lowered cap: %v %q", ok, status)
	}
	ok, status = Admit("mock", false, 3, 3, 1)
	if !ok || status != "" {
		t.Fatalf("outside the write window the normal path stays: %v %q", ok, status)
	}
	ok, status = Admit("gluesys", true, 5, 3, 1)
	if !ok || status != "글루시스 대기" {
		t.Fatalf("gluesys must not block: %v %q", ok, status)
	}
	if ModeActive("") || !ModeActive("mock") {
		t.Fatal("mode gate")
	}
}
