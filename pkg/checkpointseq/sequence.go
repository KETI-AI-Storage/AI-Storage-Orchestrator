// Package checkpointseq는 체크포인트 쓰기 전후의 순서를 계산한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
//
// CHECKPOINT_WRITE_MODE 가 비어 있으면 빈 순서와 기존 상한을 돌려준다.
// mock 이고 체크포인트 쓰기 창이면 Admit 이 동시 이동 수를 낮춘다. gluesys 는 데이터 이동을 호출하지 않는다.
package checkpointseq

import (
	"fmt"
	"strings"
)

const EnvMode = "CHECKPOINT_WRITE_MODE"

// Sequence 는 쓰기가 예상될 때의 순서와, 그 동안 쓸 이동 상한이다.
//
// writeCap 은 normalCap 보다 작아야 한다. 아니면 순서를 만들지 않는다.
func Sequence(mode string, writeSoon bool, normalCap, writeCap int) (steps []string, cap int, status string) {
	cap = normalCap
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "off", "false", "0":
		return nil, cap, ""
	case "gluesys":
		return nil, cap, "글루시스 대기"
	case "mock":
		if !writeSoon {
			return nil, cap, ""
		}
		if writeCap >= normalCap || writeCap < 1 || normalCap < 1 {
			return nil, cap, "write cap must be lower than the normal cap"
		}
		return []string{"predict-write", "spread-load", "lower-move-cap", "demote-previous-checkpoint"}, writeCap, "mock"
	default:
		return nil, cap, "unknown checkpoint mode"
	}
}

// ModeActive 는 mock 또는 gluesys 일 때만 참이다. 비어 있으면 이동 허용 경로는 이 패키지를 쓰지 않는다.
func ModeActive(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "mock", "gluesys":
		return true
	default:
		return false
	}
}

// Admit 은 체크포인트 쓰기 창에서 이미 진행 중인 이동이 낮춘 상한 이상이면 새 이동을 거절한다.
//
// gluesys 와 상한이 잘못된 mock 은 거절하지 않고 사유만 돌려준다.
func Admit(mode string, writeSoon bool, inFlight, normalLimit, writeLimit int) (bool, string) {
	_, cap, status := Sequence(mode, writeSoon, normalLimit, writeLimit)
	if status != "mock" {
		return true, status
	}
	if inFlight >= cap {
		return false, fmt.Sprintf("in flight %d >= checkpoint move cap %d", inFlight, cap)
	}
	return true, status
}
