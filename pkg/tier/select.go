// Package tier의 provider 선택은 환경변수로 읽기(provider)와 쓰기(이동 요청자)를 고른다.
// 기본 경로: 판정=synthetic(개발)·gluesys(실증), 이동=Coordinator+요청자(disabled 기본).
// Lustre 직접 접근(lfs)은 비상 경로로 격리해 TIER_LUSTRE_EMERGENCY=true일 때만 켠다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// Selection은 선택된 판정·이동 구현이다.
type Selection struct {
	Reader Reader
	Writer Writer
}

// Select는 TIER_PROVIDER(synthetic|gluesys|lustre)와 TIER_MOVER(disabled|annotation|api)로 구현을 고른다.
func Select(c kubernetes.Interface, m *Mapping, hist HistoryStore, env func(string) string) (Selection, error) {
	get := func(k string) string { return strings.TrimSpace(env(k)) }
	var sel Selection
	switch kind := strings.ToLower(get("TIER_PROVIDER")); kind {
	case "", SourceSynthetic:
		sel.Reader = &Synthetic{Client: c, Mapping: m, History: hist}
	case SourceGluesys:
		sel.Reader = &Gluesys{Client: c, Mapping: m, Lookup: UnspecifiedLookup{Endpoint: get("GLUESYS_LOOKUP_ENDPOINT")}}
	case SourceLustre:
		l, err := emergencyLustre(c, m, hist, get)
		if err != nil {
			return sel, err
		}
		// 비상 경로는 판정·이동 모두 호스트 lfs로 직접 수행한다(요청자 경로를 거치지 않음).
		return Selection{Reader: l, Writer: l}, nil
	default:
		return sel, fmt.Errorf("unknown TIER_PROVIDER %q (synthetic|gluesys|lustre)", kind)
	}
	rq, err := NewMoveRequester(get("TIER_MOVER"))
	if err != nil {
		return sel, err
	}
	co := &Coordinator{Reader: sel.Reader, Mapping: m, Requester: rq, History: hist}
	if rq.Mode() != "disabled" {
		if co.VerifyTimeout, err = requiredDuration(get, "TIER_MOVE_VERIFY_TIMEOUT"); err != nil {
			return sel, err
		}
		if co.VerifyInterval, err = requiredDuration(get, "TIER_MOVE_VERIFY_INTERVAL"); err != nil {
			return sel, err
		}
	}
	sel.Writer = co
	return sel, nil
}

func requiredDuration(get func(string) string, key string) (time.Duration, error) {
	v := get(key)
	if v == "" {
		return 0, fmt.Errorf("TIER_MOVER가 disabled가 아니면 %s가 필요함(이동 이력 확인 기준)", key)
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s=%q: 양의 기간이어야 함", key, v)
	}
	return d, nil
}

func emergencyLustre(c kubernetes.Interface, m *Mapping, hist HistoryStore, get func(string) string) (*Lustre, error) {
	if !strings.EqualFold(get("TIER_LUSTRE_EMERGENCY"), "true") {
		return nil, fmt.Errorf("TIER_PROVIDER=lustre는 비상 경로: TIER_LUSTRE_EMERGENCY=true(차트 tier.lustre.emergencyEnabled)일 때만 활성화")
	}
	socket := get("TIER_LUSTRE_SOCKET")
	if socket == "" {
		return nil, fmt.Errorf("TIER_PROVIDER=lustre에는 TIER_LUSTRE_SOCKET이 필요함")
	}
	root := get("TIER_LUSTRE_ROOT")
	if root == "" {
		return nil, fmt.Errorf("TIER_PROVIDER=lustre에는 TIER_LUSTRE_ROOT가 필요함")
	}
	pathKey := get("TIER_LUSTRE_CSI_PATH_ATTRIBUTE")
	pathOf := func(pv *corev1.PersistentVolume) string {
		if pv.Spec.CSI != nil && pathKey != "" {
			return pv.Spec.CSI.VolumeAttributes[pathKey]
		}
		return PVPath(pv)
	}
	return &Lustre{Client: c, Mapping: m, Runner: NewUnixRunner(socket), History: hist, Root: root, PathOf: pathOf}, nil
}
