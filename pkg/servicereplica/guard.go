// Package servicereplica는 최소 가용 복제본 아래로 줄어드는 축소를 막는다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
//
// ORCHESTRATOR_SERVICE_MIN_AVAILABLE 가 비어 있으면 기존 축소 판단을 바꾸지 않는다.
// 비교에 쓰는 수는 스케일러가 이미 읽은 복제본 수다. ready 파드 수를 따로 조회하지 않는다.
package servicereplica

import (
	"fmt"
	"strconv"
	"strings"
)

// EnvMinAvailable 는 축소 후 남겨야 하는 복제본 수다.
const EnvMinAvailable = "ORCHESTRATOR_SERVICE_MIN_AVAILABLE"

// AllowScaleDown 은 환경변수가 없을 때 축소를 그대로 둔다.
func AllowScaleDown(getenv func(string) string, current, next int32) (string, bool) {
	if getenv == nil {
		return "", true
	}
	raw := strings.TrimSpace(getenv(EnvMinAvailable))
	if raw == "" {
		return "", true
	}
	min, err := strconv.Atoi(raw)
	if err != nil || min < 0 {
		return "min available is not a non-negative integer", false
	}
	if next >= current {
		return "", true
	}
	if int(next) >= min {
		return fmt.Sprintf("scale-down stays at or above min available %d", min), true
	}
	return fmt.Sprintf("scale-down %d -> %d would pass min available %d", current, next, min), false
}
