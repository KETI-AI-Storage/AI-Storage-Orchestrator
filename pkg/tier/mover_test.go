// Package tier의 이동 요청 테스트는 모드 무관 공통 로직(요청·이력 확인·unverified·trigger·dry-run)을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeRequester struct {
	mode      string
	submitErr error
	states    []RequesterStatus
	submitted []MoveIntent
	polls     int
}

func (f *fakeRequester) Mode() string { return f.mode }
func (f *fakeRequester) Submit(_ context.Context, in MoveIntent) (string, error) {
	f.submitted = append(f.submitted, in)
	return "req-1", f.submitErr
}
func (f *fakeRequester) History(_ context.Context, id string) (RequesterStatus, error) {
	f.polls++
	if len(f.states) == 0 {
		return RequesterStatus{State: RequestPending}, nil
	}
	s := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return s, nil
}

func coordinator(t *testing.T, rq MoveRequester, h *memHistory) *Coordinator {
	return &Coordinator{Reader: &Synthetic{Client: cluster(), Mapping: mapping(t)}, Mapping: mapping(t), Requester: rq, History: h,
		VerifyTimeout: 30 * time.Millisecond, VerifyInterval: time.Millisecond}
}

// TestMoverDisabledRejects는 기본값 disabled가 dry-run을 포함해 사유와 함께 중단하는지 검증한다.
func TestMoverDisabledRejects(t *testing.T) {
	h := &memHistory{}
	c := coordinator(t, DisabledRequester{}, h)
	for _, exec := range []bool{false, true} {
		rec, err := c.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Execute: exec})
		if !errors.Is(err, ErrMoveDisabled) || rec.Status != StatusRejected || !strings.Contains(rec.Error, "tier.mover=disabled") {
			t.Fatalf("execute=%v: %+v, %v", exec, rec, err)
		}
	}
}

// TestMoverStubAdaptersStopOnExecute는 annotation·api 어댑터가 실행 시 "규격 미확정"으로 중단하고 dry-run은 기록만 하는지 검증한다.
func TestMoverStubAdaptersStopOnExecute(t *testing.T) {
	for _, rq := range []MoveRequester{AnnotationRequester{}, APIRequester{}} {
		h := &memHistory{}
		c := coordinator(t, rq, h)
		rec, err := c.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3"})
		if err != nil || rec.Status != StatusDryRun || !strings.Contains(rec.Note, rq.Mode()) {
			t.Fatalf("%s dry-run: %+v, %v", rq.Mode(), rec, err)
		}
		rec, err = c.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Execute: true})
		if !errors.Is(err, ErrMoveSpecUnspecified) || rec.Status != StatusFailed || !strings.Contains(rec.Error, "규격 미확정") {
			t.Fatalf("%s execute: %+v, %v", rq.Mode(), rec, err)
		}
		if len(h.recs) != 2 {
			t.Fatalf("%s history = %d", rq.Mode(), len(h.recs))
		}
	}
}

// TestMoverCommonFlow는 요청 생성·이력 조회 완료 확인·KETI trigger 표시·타임아웃 unverified를 검증한다.
func TestMoverCommonFlow(t *testing.T) {
	rq := &fakeRequester{mode: "fake", states: []RequesterStatus{{State: RequestPending}, {State: RequestCompleted, Detail: "pool=coldpool"}}}
	h := &memHistory{}
	c := coordinator(t, rq, h)
	rec, err := c.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Trigger: "p6", Execute: true})
	if err != nil || rec.Status != StatusCompleted || rec.Trigger != "keti-request:p6" || rec.ToPool != "coldpool" || rec.FromPool != "nvmepool" {
		t.Fatalf("completed: %+v, %v", rec, err)
	}
	if len(rq.submitted) != 1 || rq.submitted[0].ToPool != "coldpool" || rq.submitted[0].PV != "pv-l2" || rq.submitted[0].Trigger != "keti-request:p6" {
		t.Fatalf("intent = %+v", rq.submitted)
	}
	// 이력이 끝까지 pending이면 unverified로 기록하고 오류는 아니다(요청은 전달됨).
	rq2 := &fakeRequester{mode: "fake"}
	rec, err = coordinator(t, rq2, h).Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Execute: true})
	if err != nil || rec.Status != StatusUnverified || !strings.Contains(rec.Note, "타임아웃") || rq2.polls == 0 {
		t.Fatalf("unverified: %+v, %v, polls=%d", rec, err, rq2.polls)
	}
	// 이력이 실패를 보고하면 failed.
	rq3 := &fakeRequester{mode: "fake", states: []RequesterStatus{{State: RequestFailed, Detail: "no space"}}}
	rec, _ = coordinator(t, rq3, h).Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Execute: true})
	if rec.Status != StatusFailed || !strings.Contains(rec.Error, "no space") {
		t.Fatalf("failed: %+v", rec)
	}
	// 이미 대상 풀이면 요청하지 않는다.
	rq4 := &fakeRequester{mode: "fake"}
	rec, _ = coordinator(t, rq4, h).Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L2", Execute: true})
	if rec.Status != StatusNoop || len(rq4.submitted) != 0 {
		t.Fatalf("noop: %+v", rec)
	}
	if rec.Trigger != "keti-request:api" {
		t.Fatalf("default trigger = %q", rec.Trigger)
	}
}

// TestNewMoveRequester는 모드 문자열 선택과 기본값 disabled를 검증한다.
func TestNewMoveRequester(t *testing.T) {
	for in, want := range map[string]string{"": "disabled", "disabled": "disabled", "annotation": "annotation", "API": "api"} {
		rq, err := NewMoveRequester(in)
		if err != nil || rq.Mode() != want {
			t.Fatalf("%q → %v, %v", in, rq, err)
		}
	}
	if _, err := NewMoveRequester("lustre"); err == nil {
		t.Fatal("unknown mode accepted")
	}
}
