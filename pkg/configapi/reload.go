package configapi

import (
	"context"
	"log"
	"time"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"
)

// 무재시작 반영(INT-07 T4).
//
// 변경은 ConfigMap 에 쓰이고, kubelet 이 마운트 파일을 갱신하면(수십 초) 이 감시자가 읽어
// 검증한 뒤 메모리에 공개한다(metrics.StoreLive / tier.StoreLive). 검증에 실패하면 공개하지 않고
// 이전 값을 그대로 쓰며, 그 사실을 허브 이력에 rejected 로 남긴다 — 잘못된 설정이 조용히 적용되지 않는다.
const (
	// ReloaderActor 는 모듈이 스스로 거부한 이력의 주체 이름이다(사람이 아님을 알 수 있게).
	ReloaderActor = "ai-storage-orchestrator(reload)"
	// DefaultReloadInterval 은 마운트 파일 확인 주기다.
	DefaultReloadInterval = 15 * time.Second
)

// Reloader 는 파일로 들어오는 설정 변경을 감시한다.
type Reloader struct {
	svc      *Service
	interval time.Duration
	// Logf 는 로그 함수다(비면 log.Printf).
	Logf func(string, ...interface{})
	// 같은 내용을 반복 공개하지 않도록 마지막 해시를 기억한다.
	last map[string]string
	stop chan struct{}
}

// NewReloader 는 감시자를 만든다. interval 0 이면 기본값.
func NewReloader(s *Service, interval time.Duration) *Reloader {
	if interval <= 0 {
		interval = DefaultReloadInterval
	}
	return &Reloader{svc: s, interval: interval, last: map[string]string{}, stop: make(chan struct{})}
}

func (r *Reloader) logf(format string, args ...interface{}) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Once 는 한 번 확인하고 공개한 건수를 돌려준다.
func (r *Reloader) Once(ctx context.Context) int {
	published := 0
	for _, res := range r.svc.Resources() {
		if res.Kind != "file" {
			continue
		}
		snap, err := r.svc.Get(ctx, res.Name)
		if err != nil || snap.Body == "" {
			continue
		}
		if r.last[res.Name] == snap.SHA256 {
			continue
		}
		if err := r.svc.Validate(res.Name, []byte(snap.Body)); err != nil {
			r.logf("[config-api] 거부: %s 의 새 값을 쓰지 않고 이전 값을 유지한다 — %v", res.Name, err)
			r.record(ctx, res, snap.SHA256, err.Error())
			// 같은 잘못된 내용을 반복 거부하지 않도록 해시는 기억한다(공개는 하지 않는다).
			r.last[res.Name] = snap.SHA256
			continue
		}
		switch res.Name {
		case ResInefficiencyRules:
			rules, err := metrics.ParseInefficiencyRules([]byte(snap.Body), res.Name)
			if err != nil {
				continue
			}
			metrics.StoreLive(&rules)
		case ResTierMapping:
			m, err := tier.ParseMapping([]byte(snap.Body), res.Name)
			if err != nil {
				continue
			}
			tier.StoreLive(m)
		default:
			continue
		}
		r.last[res.Name] = snap.SHA256
		published++
		r.logf("[config-api] 적용: %s version=%s sha=%s (재시작 없음)", res.Name, snap.Version, snap.SHA256)
	}
	return published
}

func (r *Reloader) record(ctx context.Context, res Resource, toSHA, reason string) {
	if r.svc.recorder == nil {
		return
	}
	if err := r.svc.recorder.Record(ctx, ChangeRecord{
		Actor: ReloaderActor, Module: res.Module, Resource: res.Name,
		ToSHA256: toSHA, Result: "rejected", Reason: "모듈이 다시 읽을 때 거부: " + reason,
	}); err != nil {
		r.logf("[config-api] 거부 이력 기록 실패 resource=%s: %v", res.Name, err)
	}
}

// Start 는 주기 확인을 시작한다(한 번은 즉시).
func (r *Reloader) Start(ctx context.Context) {
	go func() {
		r.Once(ctx)
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.stop:
				return
			case <-t.C:
				r.Once(ctx)
			}
		}
	}()
}

// Stop 은 주기 확인을 멈춘다.
func (r *Reloader) Stop() { close(r.stop) }
