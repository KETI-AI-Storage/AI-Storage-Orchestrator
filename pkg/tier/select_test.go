// Package tier의 provider 선택 테스트는 기본 경로와 Lustre 비상 경로 격리를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// TestSelectProviders는 provider·mover 선택, 기본값(synthetic·disabled), Lustre 비상 플래그 요구를 검증한다.
func TestSelectProviders(t *testing.T) {
	m := mapping(t)
	sel, err := Select(cluster(), m, nil, envMap(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sel.Reader.(*Synthetic); !ok {
		t.Fatalf("default reader = %T", sel.Reader)
	}
	co, ok := sel.Writer.(*Coordinator)
	if !ok || co.Requester.Mode() != "disabled" {
		t.Fatalf("default writer = %T %+v", sel.Writer, sel.Writer)
	}
	sel, err = Select(cluster(), m, nil, envMap(map[string]string{"TIER_PROVIDER": "gluesys", "TIER_MOVER": "api", "TIER_MOVE_VERIFY_TIMEOUT": "2m", "TIER_MOVE_VERIFY_INTERVAL": "5s"}))
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := sel.Reader.(*Gluesys); !ok || g.Lookup == nil {
		t.Fatalf("gluesys reader = %T", sel.Reader)
	}
	co = sel.Writer.(*Coordinator)
	if co.Requester.Mode() != "api" || co.VerifyTimeout != 2*time.Minute || co.VerifyInterval != 5*time.Second {
		t.Fatalf("coordinator = %+v", co)
	}
	// Lustre 직접 접근은 비상 플래그 없이는 켜지지 않는다.
	_, err = Select(cluster(), m, nil, envMap(map[string]string{"TIER_PROVIDER": "lustre", "TIER_LUSTRE_SOCKET": "/s", "TIER_LUSTRE_ROOT": "/l"}))
	if err == nil || !strings.Contains(err.Error(), "TIER_LUSTRE_EMERGENCY") {
		t.Fatalf("lustre without emergency flag: %v", err)
	}
	sel, err = Select(cluster(), m, nil, envMap(map[string]string{"TIER_PROVIDER": "lustre", "TIER_LUSTRE_EMERGENCY": "true", "TIER_LUSTRE_SOCKET": "/s", "TIER_LUSTRE_ROOT": "/l"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sel.Reader.(*Lustre); !ok {
		t.Fatalf("lustre reader = %T", sel.Reader)
	}
	if _, ok := sel.Writer.(*Lustre); !ok {
		t.Fatalf("lustre writer = %T", sel.Writer)
	}
	for _, bad := range []map[string]string{{"TIER_PROVIDER": "nope"}, {"TIER_MOVER": "nope"}, {"TIER_MOVER": "api", "TIER_MOVE_VERIFY_TIMEOUT": "abc", "TIER_MOVE_VERIFY_INTERVAL": "1s"}, {"TIER_MOVER": "annotation"}} {
		if _, err := Select(cluster(), m, nil, envMap(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
