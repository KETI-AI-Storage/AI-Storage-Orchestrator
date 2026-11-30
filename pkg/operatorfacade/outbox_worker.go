// Package operatorfacade는 Migration feedback outbox의 재시도와 dead-letter 처리를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-08
package operatorfacade

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

type pendingOutboxStore interface {
	ActionResultStore
	ListPendingOutbox(ctx context.Context, now time.Time) ([]*types.ActionResultV1, error)
}

// FeedbackSender는 outbox 목적지로 payload를 전달한다.
type FeedbackSender interface {
	Send(ctx context.Context, destination, payload string) error
}

// FeedbackDestinations 는 Migration 종료 결과를 알리는 outbox 목적지 이름이다.
var FeedbackDestinations = []string{"insight-feedback", "policy-feedback"}

// FeedbackEndpoints 는 목적지 이름 → HTTP endpoint 다(INSIGHT_FEEDBACK_URL / POLICY_FEEDBACK_URL).
type FeedbackEndpoints map[string]string

// Configured 는 목적지에 endpoint 가 설정되어 있는지다(공백만 있으면 미설정).
func (e FeedbackEndpoints) Configured(destination string) bool {
	return strings.TrimSpace(e[destination]) != ""
}

// HTTPFeedbackSender는 목적지별 HTTP endpoint로 feedback을 전달한다.
type HTTPFeedbackSender struct {
	Endpoints FeedbackEndpoints
	Client    *http.Client
}

// Send는 설정된 endpoint에 JSON payload를 POST한다.
func (s HTTPFeedbackSender) Send(ctx context.Context, destination, payload string) error {
	endpoint := strings.TrimSpace(s.Endpoints[destination])
	if endpoint == "" {
		return fmt.Errorf("feedback endpoint is not configured: %s", destination)
	}
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("feedback endpoint returned %s", response.Status)
	}
	return nil
}

// OutboxWorker는 실패한 feedback을 backoff 후 재시도하고 한도 초과 시 dead-letter로 보존한다.
type OutboxWorker struct {
	Store  pendingOutboxStore
	Sender FeedbackSender
	Now    func() time.Time
	Mirror migrationActionResultRecorder
}

// ProcessOnce는 현재 전달 가능한 outbox를 한 번 처리한다.
func (w OutboxWorker) ProcessOnce(ctx context.Context) error {
	if w.Store == nil || w.Sender == nil {
		return fmt.Errorf("outbox worker is not configured")
	}
	now := w.now()
	results, err := w.Store.ListPendingOutbox(ctx, now)
	if err != nil {
		return err
	}
	for _, result := range results {
		changed := false
		for index := range result.Outbox {
			entry := &result.Outbox[index]
			if entry.Status == "delivered" || entry.Status == "dead-letter" || entry.NextAttemptAt.After(now) {
				continue
			}
			if entry.MaxAttempts <= 0 {
				entry.MaxAttempts = 5
			}
			entry.Attempts++
			if sendErr := w.Sender.Send(ctx, entry.Destination, entry.Payload); sendErr != nil {
				entry.LastError = sendErr.Error()
				if entry.Attempts >= entry.MaxAttempts {
					entry.Status = "dead-letter"
				} else {
					entry.Status = "retry"
					entry.NextAttemptAt = now.Add(outboxBackoff(entry.Attempts))
				}
			} else {
				entry.Status = "delivered"
				entry.DeliveredAt = now
				entry.LastError = ""
			}
			changed = true
		}
		if changed {
			if w.Mirror != nil && result.OperatorID != "" {
				if err := w.Mirror.RecordActionResult(ctx, result.OperatorID, result); err != nil {
					return err
				}
			}
			if err := w.Store.Put(ctx, result); err != nil {
				return err
			}
		}
	}
	return nil
}

// Start는 지정 주기로 outbox를 처리한다.
func (w OutboxWorker) Start(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = w.ProcessOnce(ctx)
		}
	}
}

func (w OutboxWorker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}
func outboxBackoff(attempt int) time.Duration {
	if attempt > 5 {
		return time.Minute
	}
	return time.Duration(1<<(attempt-1)) * time.Second
}
