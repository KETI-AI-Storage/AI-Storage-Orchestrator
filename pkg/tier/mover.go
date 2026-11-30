// Package tier의 이동 요청자는 티어 이동을 직접 수행하지 않고 스토리지 측에 요청한다.
// 모드(annotation·api·disabled)와 무관한 공통 로직은 Coordinator가 맡는다:
// 요청 생성, 이동 이력 조회로 완료 확인, 타임아웃 시 unverified 기록, trigger에 KETI 요청 표시, dry-run 기본.
// Pod 재배치(체크포인트 기반 Migration Operator)와는 별개 경로다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// 이동 요청 상태(요청자 이력 조회 결과).
const (
	RequestPending   = "pending"
	RequestCompleted = "completed"
	RequestFailed    = "failed"
)

// KETITriggerPrefix는 KETI가 낸 이동 요청임을 trigger 필드에 표시한다.
const KETITriggerPrefix = "keti-request:"

var (
	// ErrMoveDisabled는 이동 요청이 꺼져 있음(tier.mover=disabled, 기본값)을 나타낸다.
	ErrMoveDisabled = errors.New("티어 이동 요청 비활성")
	// ErrMoveSpecUnspecified는 이동 요청 규격(annotation 키·API 형식)이 확정되지 않았음을 나타낸다.
	ErrMoveSpecUnspecified = errors.New("티어 이동 요청 규격 미확정")
)

// MoveIntent는 스토리지 측에 보낼 이동 요청 내용이다.
type MoveIntent struct {
	MigrationID, Namespace, PVC, PV, Path string
	FromPool, ToPool                      string
	ToTier                                Tier
	Trigger                               string
}

// RequesterStatus는 이동 이력 조회 결과다.
type RequesterStatus struct {
	State  string
	Detail string
}

// MoveRequester는 이동 요청 어댑터다.
type MoveRequester interface {
	Mode() string
	Submit(ctx context.Context, in MoveIntent) (string, error)
	History(ctx context.Context, requestID string) (RequesterStatus, error)
}

// DisabledRequester는 기본값이다. 모든 요청을 사유와 함께 거부한다.
type DisabledRequester struct{}

func (DisabledRequester) Mode() string { return "disabled" }
func (DisabledRequester) Submit(context.Context, MoveIntent) (string, error) {
	return "", fmt.Errorf("%w(tier.mover=disabled)", ErrMoveDisabled)
}
func (DisabledRequester) History(context.Context, string) (RequesterStatus, error) {
	return RequesterStatus{}, fmt.Errorf("%w(tier.mover=disabled)", ErrMoveDisabled)
}

// AnnotationRequester는 PV/PVC annotation으로 이동을 요청하는 어댑터 스텁이다(키·값 규격 미확정).
type AnnotationRequester struct{}

func (AnnotationRequester) Mode() string { return "annotation" }
func (AnnotationRequester) Submit(context.Context, MoveIntent) (string, error) {
	return "", fmt.Errorf("%w(annotation): 요청 annotation 키·값과 완료 표시 형식 합의 전", ErrMoveSpecUnspecified)
}
func (AnnotationRequester) History(context.Context, string) (RequesterStatus, error) {
	return RequesterStatus{}, fmt.Errorf("%w(annotation): 이동 이력 조회 형식 합의 전", ErrMoveSpecUnspecified)
}

// APIRequester는 글루시스 이동 요청 API 어댑터 스텁이다(엔드포인트·형식 미확정).
type APIRequester struct{ Endpoint string }

func (APIRequester) Mode() string { return "api" }
func (APIRequester) Submit(context.Context, MoveIntent) (string, error) {
	return "", fmt.Errorf("%w(api): 이동 요청 API 엔드포인트·요청 형식 합의 전", ErrMoveSpecUnspecified)
}
func (APIRequester) History(context.Context, string) (RequesterStatus, error) {
	return RequesterStatus{}, fmt.Errorf("%w(api): 이동 이력 조회 API 합의 전", ErrMoveSpecUnspecified)
}

// NewMoveRequester는 모드 문자열(TIER_MOVER)로 어댑터를 고른다. 빈 값은 disabled다.
func NewMoveRequester(mode string) (MoveRequester, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "disabled":
		return DisabledRequester{}, nil
	case "annotation":
		return AnnotationRequester{}, nil
	case "api":
		return APIRequester{}, nil
	default:
		return nil, fmt.Errorf("unknown TIER_MOVER %q (annotation|api|disabled)", mode)
	}
}

// Coordinator는 모드 무관 공통 이동 요청 로직이다(Writer 구현).
type Coordinator struct {
	Reader         Reader
	Mapping        *Mapping
	Requester      MoveRequester
	History        HistoryStore
	VerifyTimeout  time.Duration
	VerifyInterval time.Duration
}

// Move는 요청을 만들고(dry-run 기본), 실행 시 요청 전송 후 이동 이력으로 완료를 확인한다.
func (c *Coordinator) Move(ctx context.Context, req MoveRequest) (MoveRecord, error) {
	now := time.Now().UTC()
	trigger := strings.TrimSpace(req.Trigger)
	if trigger == "" {
		trigger = "api"
	}
	rec := MoveRecord{MigrationID: newMigrationID(req.Namespace, req.PVC, now), Namespace: req.Namespace, PVC: req.PVC,
		Trigger: KETITriggerPrefix + trigger, StartedAt: now, Source: "mover:" + c.Requester.Mode()}
	finish := func(status string, err error) (MoveRecord, error) {
		rec.Status, rec.FinishedAt = status, time.Now().UTC()
		if err != nil {
			rec.Error = err.Error()
		}
		log.Printf("[tier] move-request %s %s/%s %s→%s(%s) mode=%s status=%s note=%q err=%q", rec.MigrationID, req.Namespace, req.PVC,
			rec.FromPool, rec.ToPool, rec.ToTier, c.Requester.Mode(), rec.Status, rec.Note, rec.Error)
		if c.History != nil && status != StatusRejected {
			if herr := c.History.Record(ctx, rec); herr != nil {
				log.Printf("[tier] history record failed: %v", herr)
			}
		}
		return rec, err
	}
	if _, off := c.Requester.(DisabledRequester); off {
		_, err := c.Requester.Submit(ctx, MoveIntent{})
		return finish(StatusRejected, err)
	}
	cur, err := c.Reader.ResolvePVC(ctx, req.Namespace, req.PVC)
	if err != nil {
		return finish(StatusFailed, fmt.Errorf("현재 티어 판정 실패: %w", err))
	}
	rec.Path, rec.FromTier, rec.FromPool = cur.Path, cur.Tier, cur.Pool
	pool, tier, fold, err := c.Mapping.ForWrite(req.Target)
	if err != nil {
		return finish(StatusFailed, err)
	}
	rec.ToPool, rec.ToTier, rec.FoldNote = pool, tier, fold
	if cur.PV == "" {
		return finish(StatusFailed, fmt.Errorf("pvc %s/%s is not bound: %s", req.Namespace, req.PVC, cur.Reason))
	}
	if cur.Pool != "" && cur.Pool == pool {
		return finish(StatusNoop, nil)
	}
	intent := MoveIntent{MigrationID: rec.MigrationID, Namespace: req.Namespace, PVC: req.PVC, PV: cur.PV, Path: cur.Path,
		FromPool: cur.Pool, ToPool: pool, ToTier: tier, Trigger: rec.Trigger}
	if !req.Execute {
		rec.Note = fmt.Sprintf("dry-run: 요청 모드 %s, 실행(execute=true) 시 요청 전송", c.Requester.Mode())
		return finish(StatusDryRun, nil)
	}
	id, err := c.Requester.Submit(ctx, intent)
	if err != nil {
		return finish(StatusFailed, err)
	}
	rec.Commands = []string{fmt.Sprintf("request %s id=%s", c.Requester.Mode(), id)}
	deadline := time.Now().Add(c.VerifyTimeout)
	for {
		st, herr := c.Requester.History(ctx, id)
		switch {
		case herr != nil:
			rec.Note = "이동 이력 조회 실패: " + herr.Error()
		case st.State == RequestCompleted:
			rec.Note = st.Detail
			return finish(StatusCompleted, nil)
		case st.State == RequestFailed:
			return finish(StatusFailed, fmt.Errorf("스토리지 측 이동 실패: %s", st.Detail))
		}
		if !time.Now().Before(deadline) {
			rec.Note = strings.TrimPrefix(rec.Note+"; ", "; ") + fmt.Sprintf("이동 이력 확인 타임아웃(%s): 요청은 전달됐으나 완료 미확인", c.VerifyTimeout)
			return finish(StatusUnverified, nil)
		}
		select {
		case <-ctx.Done():
			rec.Note = "이동 이력 확인 중단: " + ctx.Err().Error()
			return finish(StatusUnverified, nil)
		case <-time.After(c.VerifyInterval):
		}
	}
}
