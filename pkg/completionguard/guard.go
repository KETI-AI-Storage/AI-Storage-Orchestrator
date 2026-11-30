// Package completionguard는 완료형 워크로드를 체크포인트·단계 경계에서만 옮기게 한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
//
// ORCHESTRATOR_COMPLETION_BOUNDARY 가 true 가 아니면 기존 이동을 막지 않는다.
package completionguard

import "strings"

// Env 는 완료형 경계 가드다. 현장 기본은 비어 있다.
const Env = "ORCHESTRATOR_COMPLETION_BOUNDARY"

// AllowMigration 은 완료형이 경계 단계가 아닐 때 이동을 거절한다.
//
// 형태가 completion 이 아니면 판단하지 않는다. 형태가 없으면 완료형으로 간주하지 않는다.
func AllowMigration(getenv func(string) string, form, stage string) (bool, string) {
	if getenv == nil || !strings.EqualFold(strings.TrimSpace(getenv(Env)), "true") {
		return true, ""
	}
	if !strings.EqualFold(strings.TrimSpace(form), "completion") {
		return true, ""
	}
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "checkpoint", "checkpoint-write", "stage-boundary":
		return true, "completion boundary"
	default:
		return false, "completion workload moves only at a checkpoint or stage boundary"
	}
}

// Form 은 요청 어노테이션에서 실행 형태를 읽는다. 없으면 빈 문자열이다.
func Form(annotations ...map[string]string) string {
	keys := []string{"apollo.ai-storage/execution-form", "workload.keti.io/execution-form"}
	for _, ann := range annotations {
		for _, key := range keys {
			if v := strings.TrimSpace(ann[key]); v != "" {
				return v
			}
		}
	}
	return ""
}
