package types

import (
	"strings"
	"testing"
)

func TestP6LineCarriesRollbackStatus(t *testing.T) {
	cases := []struct {
		eff  OperatorEffectV1
		want string
	}{
		{OperatorEffectV1{Operator: "scaling", Effect: EffectDegraded, RollbackRequired: true, RollbackStatus: string(ActionResultRollbackNotSupported),
			RollbackSwitch: "SCALING_ROLLBACK_ENABLED", RollbackReason: "disabled"}, "rollback=disabled(SCALING_ROLLBACK_ENABLED=false)"},
		{OperatorEffectV1{Operator: "scaling", Effect: EffectDegraded, RollbackRequired: true, RollbackStatus: string(ActionResultRolledBack)}, "rollback=rolled_back"},
		{OperatorEffectV1{Operator: "caching", Effect: EffectDegraded, RollbackRequired: true, RollbackStatus: string(ActionResultRollbackSkipped),
			RollbackReason: "claim mounted by ml/a"}, "rollback=skipped(claim mounted by ml/a)"},
		{OperatorEffectV1{Operator: "loadbalance", Effect: EffectDegraded, RollbackRequired: true, RollbackStatus: string(ActionResultRollbackFailed),
			RollbackReason: "executor not configured"}, "rollback=rollback_failed(executor not configured)"},
		{OperatorEffectV1{Operator: "scaling", Effect: EffectNoEffect, RollbackStatus: RollbackNotRequired}, "rollback=not_required"},
	}
	for _, c := range cases {
		line := c.eff.P6Line("succeeded", "x=1")
		if !strings.Contains(line, c.want+" reason=") || !strings.Contains(line, "x=1 ") {
			t.Fatalf("line %q does not carry %q before reason", line, c.want)
		}
	}
	// 롤백 기록이 없는 판정(이전 형식)은 줄이 바뀌지 않는다.
	if line := (&OperatorEffectV1{Operator: "migration", Effect: EffectImproved}).P6Line("succeeded", ""); strings.Contains(line, "rollback=") {
		t.Fatalf("no rollback record must not add a rollback field: %q", line)
	}
}

func TestOperatorEffectCloneKeepsRollbackRecord(t *testing.T) {
	e := &OperatorEffectV1{RollbackRequired: true, RollbackStatus: "rolled_back", RollbackReason: "r", RollbackSwitch: "S"}
	c := e.Clone()
	if !c.RollbackRequired || c.RollbackStatus != "rolled_back" || c.RollbackReason != "r" || c.RollbackSwitch != "S" {
		t.Fatalf("clone %+v", c)
	}
}
