package controller

// v2.13 bundle 1: caching/provisioning 효과의 워크로드 스토리지 판정 — DEGRADED 를 낼 수 있게 한다.
//
// 기존 판정(caching=cache_copy_verified, provisioning=blocked_workload_unblocked)은 0/1 이라 "나빠짐"이 없어
// 롤백(CACHING_/PROVISIONING_ROLLBACK_ENABLED)이 실행될 수 없었다. 이 판정은 기존 판정에 덧붙는다:
//   - 지표: 워크로드 trace 의 io-observer 스냅샷 storage_wait_ratio(파드 cgroup io.pressure some Δ/구간, 낮을수록 좋음).
//     available·non-stale 값만 쓴다. 표본이 없으면 미측정(UNKNOWN) — 값을 만들지 않는다.
//   - 판정: 보고서 규칙 그대로(JudgeReportEffect, ReportRule: 개선 10 %, 실패 g <= -10 % 이고 < -2×SE, 최소 표본).
//   - 합치기: 스토리지 판정이 DEGRADED 면 operator 효과를 DEGRADED 로 바꾸고(사유에 원래 판정을 남김) 롤백 절차를 탄다.
//     그 밖(IMPROVED/NO_EFFECT/UNKNOWN)은 원래 판정을 바꾸지 않고 사유에 스토리지 판정을 덧붙인다.
//   - 해당 operator 의 롤백 스위치가 꺼져 있으면 판정 자체를 하지 않는다(재측정 대기·사유 변화 없음 = 기존과 같음).
//     이 판정의 유일한 소비자가 롤백이기 때문이다.

import (
	"context"
	"fmt"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// WorkloadStorageEffectInput 은 동작 한 건의 워크로드 스토리지 판정 입력이다.
type WorkloadStorageEffectInput struct {
	Operator string
	TraceID  string
	// Pod 가 있으면("ns/name") 그 파드 스냅샷만, 비면 trace 의 모든 파드 스냅샷을 쓴다.
	Pod string
	// ExcludePods 는 빼는 파드("ns/name", 예: 캐시 복사 파드)다.
	ExcludePods []string
	// ActedAt 은 동작 시각이다(caching = 복사 시작, provisioning = claim Bound).
	ActedAt time.Time
}

// WorkloadStorageEffect 는 판정 결과다(Effect 는 types.Effect* 이름).
type WorkloadStorageEffect struct {
	Effect, Basis, Reason string
	Report                *types.ReportJudgement
}

// WorkloadStorageEffectJudge 는 trace 스냅샷으로 동작 전후를 판정한다(operatorfacade.WorkloadStorageEffect, 블로킹).
type WorkloadStorageEffectJudge interface {
	JudgeWorkloadStorage(ctx context.Context, in WorkloadStorageEffectInput) WorkloadStorageEffect
}

// applyWorkloadStorageEffect 는 스토리지 판정을 operator 효과에 합친다(파일 머리 주석의 규칙).
func applyWorkloadStorageEffect(eff *types.OperatorEffectV1, se WorkloadStorageEffect) {
	basis := se.Basis
	if basis == "" {
		basis = "workload storage"
	}
	if se.Report != nil {
		eff.Report = se.Report
	}
	if se.Effect == types.EffectDegraded {
		prev := eff.Effect
		eff.Effect = types.EffectDegraded
		eff.Verification = types.VerificationVerified
		eff.Reason = fmt.Sprintf("%s failure: %s; %s judgement was %s: %s", basis, se.Reason, orDash(eff.Basis), orDash(prev), eff.Reason)
		return
	}
	eff.Reason = fmt.Sprintf("%s; %s %s: %s", eff.Reason, basis, orDash(se.Effect), se.Reason)
}
