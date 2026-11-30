// Package tier의 글루시스 provider 테스트는 조회 API 규격 미확정 시 판정 보류를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeLookup struct {
	info  GluesysTierInfo
	err   error
	calls []GluesysLookupQuery
}

func (f *fakeLookup) LookupTier(_ context.Context, q GluesysLookupQuery) (GluesysTierInfo, error) {
	f.calls = append(f.calls, q)
	return f.info, f.err
}

// TestGluesysUnspecifiedLookupHoldsTier는 규격 미확정 스텁이 "조회 API 규격 미확정"으로 중단하고 티어를 미확인으로 두는지 검증한다.
func TestGluesysUnspecifiedLookupHoldsTier(t *testing.T) {
	g := &Gluesys{Client: cluster(), Mapping: mapping(t), Lookup: UnspecifiedLookup{}}
	r, err := g.ResolvePVC(context.Background(), ns, "t-l2")
	if !errors.Is(err, ErrLookupSpecUnspecified) || !strings.Contains(err.Error(), "조회 API 규격 미확정") {
		t.Fatalf("err = %v", err)
	}
	if r.Tier != Unknown || r.Source != SourceGluesys || r.Basis != "gluesys-lookup-api" || !strings.Contains(r.Reason, "미확인") {
		t.Fatalf("reading = %+v", r)
	}
	if r.PV != "pv-l2" || r.Path == "" {
		t.Fatalf("KETI가 조회한 PV 식별 정보가 빠짐: %+v", r)
	}
}

// TestGluesysLookupResult는 조회 결과의 풀을 매핑으로 티어로 바꾸고, 모르는 풀은 미확인으로 두는지 검증한다.
func TestGluesysLookupResult(t *testing.T) {
	lk := &fakeLookup{info: GluesysTierInfo{Pool: "coldpool"}}
	g := &Gluesys{Client: cluster(), Mapping: mapping(t), Lookup: lk}
	r, err := g.ResolvePVC(context.Background(), ns, "t-l2")
	if err != nil || r.Tier != Tier2 || r.Pool != "coldpool" {
		t.Fatalf("reading = %+v, %v", r, err)
	}
	if len(lk.calls) != 1 || lk.calls[0].PV != "pv-l2" || lk.calls[0].Path != "/mnt/nfs-volume/l2" {
		t.Fatalf("lookup query = %+v", lk.calls)
	}
	lk.info = GluesysTierInfo{Pool: "mystery"}
	r, err = g.ResolvePVC(context.Background(), ns, "t-l2")
	if err != nil || r.Tier != Unknown || !strings.Contains(r.Reason, "mystery") {
		t.Fatalf("unknown pool = %+v, %v", r, err)
	}
	// 바인딩 전 PVC는 API를 부르지 않고 보류한다.
	lk.calls = nil
	r, err = g.ResolvePVC(context.Background(), ns, "t-pending")
	if err != nil || r.Tier != Unknown || len(lk.calls) != 0 {
		t.Fatalf("pending = %+v, %v, calls=%v", r, err, lk.calls)
	}
}

// TestResolverAdapterKeepsHeldReading은 판정 보류(오류) 시에도 tier=unknown·출처·사유가 스냅샷으로 전달되는지 검증한다.
func TestResolverAdapterKeepsHeldReading(t *testing.T) {
	g := &Gluesys{Client: cluster(), Mapping: mapping(t), Lookup: UnspecifiedLookup{}}
	tier, pool, src, reason, err := ResolverAdapter{Reader: g}.ResolvePVC(context.Background(), ns, "t-l2")
	if err != nil || tier != string(Unknown) || pool != "" || src != "gluesys(gluesys-lookup-api)" || !strings.Contains(reason, "조회 API 규격 미확정") {
		t.Fatalf("adapter = %q %q %q %q %v", tier, pool, src, reason, err)
	}
}

// TestGluesysNilLookupNoSharedWrite는 Lookup이 nil이어도 공유 필드를 쓰지 않고(경합 없음) 규격 미확정으로 중단하는지 검증한다.
func TestGluesysNilLookupNoSharedWrite(t *testing.T) {
	g := &Gluesys{Client: cluster(), Mapping: mapping(t)}
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() { _, _ = g.ResolvePVC(context.Background(), ns, "t-l2"); done <- struct{}{} }()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	if g.Lookup != nil {
		t.Fatalf("ResolvePVC가 공유 Lookup 필드를 바꿈: %T", g.Lookup)
	}
	if _, err := g.ResolvePVC(context.Background(), ns, "t-l2"); !errors.Is(err, ErrLookupSpecUnspecified) {
		t.Fatalf("err = %v", err)
	}
}
