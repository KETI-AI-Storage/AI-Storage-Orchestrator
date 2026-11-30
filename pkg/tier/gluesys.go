// Package tier의 글루시스 provider는 워크샵 역할 분담(글루시스=노드 로컬 조회 API 제공,
// KETI=API 호출·수집 → CR 게시 → Insight Trace 변환)에 따라 티어 판정을 조회 API에 맡긴다.
// 조회 API 규격이 확정되기 전에는 UnspecifiedLookup이 호출을 중단하고, 티어는 미확인으로 보류한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
)

// ErrLookupSpecUnspecified는 글루시스 조회 API 규격이 확정되지 않아 호출할 수 없음을 나타낸다.
var ErrLookupSpecUnspecified = errors.New("글루시스 조회 API 규격 미확정")

// GluesysLookupQuery는 KETI가 Kubernetes에서 확인한 볼륨 식별 정보다(조회 API 요청 입력).
type GluesysLookupQuery struct {
	PV           string
	Path         string
	VolumeHandle string
}

// GluesysTierInfo는 조회 API가 돌려줄 볼륨 계층 정보다(규격 확정 시 필드 보강).
type GluesysTierInfo struct {
	Pool       string
	ObservedAt time.Time
}

// GluesysLookup은 글루시스 노드 로컬 조회 API 클라이언트다.
type GluesysLookup interface {
	LookupTier(ctx context.Context, q GluesysLookupQuery) (GluesysTierInfo, error)
}

// UnspecifiedLookup은 규격 미확정 상태의 클라이언트다. 엔드포인트가 설정돼 있어도 요청 형식이 없어 호출하지 않는다.
type UnspecifiedLookup struct {
	Endpoint string
}

// LookupTier는 항상 규격 미확정으로 중단한다.
func (u UnspecifiedLookup) LookupTier(context.Context, GluesysLookupQuery) (GluesysTierInfo, error) {
	where := "엔드포인트 미설정"
	if strings.TrimSpace(u.Endpoint) != "" {
		where = "엔드포인트 " + u.Endpoint
	}
	return GluesysTierInfo{}, fmt.Errorf("%w(%s): 요청·응답 형식 합의 전이라 호출하지 않음", ErrLookupSpecUnspecified, where)
}

// Gluesys는 조회 API로 티어를 판정하는 provider(읽기)다. 쓰기는 Coordinator(이동 요청자)가 맡는다.
type Gluesys struct {
	Client  kubernetes.Interface
	Mapping *Mapping
	Lookup  GluesysLookup
}

// ResolvePVC는 PVC→PV 식별 정보를 모아 조회 API를 호출한다. 조회 실패 시 티어는 미확인(판정 보류)이다.
func (g *Gluesys) ResolvePVC(ctx context.Context, ns, name string) (Reading, error) {
	r := Reading{Namespace: ns, PVC: name, Source: SourceGluesys, Tier: Unknown, Basis: "gluesys-lookup-api"}
	pvc, pv, err := lookup(ctx, g.Client, ns, name)
	if err != nil {
		return r, err
	}
	r.StorageClass = scName(pvc, pv)
	if pv == nil {
		r.Reason = "PVC가 아직 PV에 바인딩되지 않아 조회 대상 볼륨 없음(판정 보류)"
		return r, nil
	}
	r.PV, r.Path = pv.Name, PVPath(pv)
	q := GluesysLookupQuery{PV: pv.Name, Path: r.Path}
	if pv.Spec.CSI != nil {
		q.VolumeHandle = pv.Spec.CSI.VolumeHandle
	}
	lk := g.Lookup
	if lk == nil {
		lk = UnspecifiedLookup{}
	}
	info, err := lk.LookupTier(ctx, q)
	if err != nil {
		r.Reason = "티어 미확인(판정 보류): " + err.Error()
		return r, fmt.Errorf("gluesys tier read: %w", err)
	}
	t, ok := g.Mapping.TierOfPool(info.Pool)
	if !ok {
		r.Reason = fmt.Sprintf("티어 미확인(판정 보류): 조회 API 풀 %q가 매핑에 없음", info.Pool)
		return r, nil
	}
	r.Tier, r.Pool = t, info.Pool
	return r, nil
}
