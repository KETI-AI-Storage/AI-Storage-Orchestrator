package controller

// v2.13 bundle 1: operator(scaling/loadbalance/caching/provisioning) 실행 후 효과 판정 — 실패(DEGRADED) 시 롤백.
//
// 보고서 공통 절차: 효과 미달 → "롤백: 이전 상태 복원", 기록 = 조건·근거·결과·롤백 여부.
//   - 실패는 DEGRADED 뿐이다. NO_EFFECT(판정 보류)와 UNKNOWN(미측정)은 롤백하지 않는다(rollback_status=not_required).
//   - operator 마다 스위치(env)가 있고 기본은 꺼짐이다. 꺼져 있으면 rollback_required=true 와
//     rollback_status=rollback_not_supported(사유에 스위치 이름)만 남기고 아무것도 하지 않는다.
//   - 결과는 effect.rollback_required / rollback_status / rollback_reason 과 [P6] 줄의 rollback=<상태> 로 남는다.
//
// migration 롤백(MIGRATION_ROLLBACK_ENABLED, operatorfacade/workload_guard.go)은 이 파일과 무관하다.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

const (
	ScalingRollbackSwitch      = "SCALING_ROLLBACK_ENABLED"
	LoadbalanceRollbackSwitch  = "LOADBALANCE_ROLLBACK_ENABLED"
	CachingRollbackSwitch      = "CACHING_ROLLBACK_ENABLED"
	ProvisioningRollbackSwitch = "PROVISIONING_ROLLBACK_ENABLED"
)

// OperatorRollbackSwitches 는 operator 별 롤백 스위치다(모두 기본 꺼짐).
type OperatorRollbackSwitches struct {
	Scaling, Loadbalance, Caching, Provisioning bool
}

// LoadOperatorRollbackSwitches 는 env 를 읽는다. 값이 정확히 "true"(대소문자·공백 무시)일 때만 켜진다.
func LoadOperatorRollbackSwitches(getenv func(string) string) OperatorRollbackSwitches {
	on := func(k string) bool { return strings.EqualFold(strings.TrimSpace(getenv(k)), "true") }
	return OperatorRollbackSwitches{
		Scaling:      on(ScalingRollbackSwitch),
		Loadbalance:  on(LoadbalanceRollbackSwitch),
		Caching:      on(CachingRollbackSwitch),
		Provisioning: on(ProvisioningRollbackSwitch),
	}
}

// beginRollback 은 판정에 롤백 필요 여부를 기록하고, 실제로 되돌려야 하면 true 다(상태는 rollback_pending).
func beginRollback(eff *types.OperatorEffectV1, enabled bool, switchName string) bool {
	if eff.Effect != types.EffectDegraded {
		eff.RollbackRequired = false
		eff.RollbackStatus = types.RollbackNotRequired
		eff.RollbackReason = fmt.Sprintf("effect %s is not a failure (only DEGRADED rolls back)", orDash(eff.Effect))
		return false
	}
	eff.RollbackRequired = true
	eff.RollbackSwitch = switchName
	if !enabled {
		setRollback(eff, types.ActionResultRollbackNotSupported, fmt.Sprintf("effect DEGRADED; rollback is disabled (%s=false), previous state not restored", switchName))
		return false
	}
	setRollback(eff, types.ActionResultRollbackPending, "effect DEGRADED; restoring the previous state")
	return true
}

func setRollback(eff *types.OperatorEffectV1, status types.ActionResultStatus, reason string) {
	eff.RollbackStatus = string(status)
	eff.RollbackReason = reason
}

// ClaimUsersReader 는 claim 을 볼륨으로 쓰는 종료되지 않은 파드(ns/name)를 읽는다(pkg/k8s.PodsUsingClaim).
// caching/provisioning 롤백은 이것으로 "쓰는 파드가 없음"을 확인한 claim 만 지운다. 확인할 수 없으면 지우지 않는다.
type ClaimUsersReader interface {
	PodsUsingClaim(ctx context.Context, namespace, claim string) ([]string, error)
}

// deleteUnusedClaim 은 claim 을 쓰는 파드가 없을 때만 del 로 지우고 롤백 결과를 기록한다(what = "cache claim" 등).
func deleteUnusedClaim(eff *types.OperatorEffectV1, users ClaimUsersReader, namespace, name, what string, del func(ctx context.Context) error) {
	id := namespace + "/" + name
	if users == nil {
		setRollback(eff, types.ActionResultRollbackSkipped, fmt.Sprintf("cannot check whether a pod uses %s %s (pod reader not configured); claim kept", what, id))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pods, err := users.PodsUsingClaim(ctx, namespace, name)
	if err != nil {
		setRollback(eff, types.ActionResultRollbackSkipped, fmt.Sprintf("pods using %s %s unreadable (%v); claim kept", what, id, err))
		return
	}
	if len(pods) > 0 {
		setRollback(eff, types.ActionResultRollbackSkipped, fmt.Sprintf("%s %s is used by pod(s) %s; claim kept", what, id, strings.Join(pods, ",")))
		return
	}
	if err := del(ctx); err != nil {
		setRollback(eff, types.ActionResultRollbackFailed, fmt.Sprintf("delete %s %s: %v", what, id, err))
		return
	}
	setRollback(eff, types.ActionResultRolledBack, fmt.Sprintf("effect DEGRADED; %s %s created by this job deleted (no pod uses it)", what, id))
}
