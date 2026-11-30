// Package types는 4대 비효율 원인 판정 결과 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package types

import "time"

const InefficiencyAPIVersionV1 = "diagnosis.apollo.keti/v1"

// 원인 식별자(규격 비효율 원인 매칭 NO.1~4).
const (
	CauseLocalityLoss    = "locality_loss"
	CauseTierMismatch    = "tier_mismatch"
	CauseStageRetransfer = "stage_retransfer"
	CauseQueueContention = "queue_contention"
)

// 판정값.
const (
	VerdictEstablished    = "established"     // 성립
	VerdictNotEstablished = "not_established" // 미성립
	VerdictUndetermined   = "undetermined"    // 판정불가
)

// Indicator는 판단값 하나다(근거값·임계값·충족 여부·출처).
type Indicator struct {
	Name         string   `json:"name"`
	Value        *float64 `json:"value,omitempty"`
	Text         string   `json:"text,omitempty"` // 분류형 판단값(I/O 유형, 티어 등)
	Op           string   `json:"op,omitempty"`   // ">=", "<=", "==", "!="
	Threshold    *float64 `json:"threshold,omitempty"`
	Met          *bool    `json:"met,omitempty"`
	Availability string   `json:"availability"`
	Source       string   `json:"source,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

// CauseJudgment는 원인 하나의 판정이다.
type CauseJudgment struct {
	Cause         string      `json:"cause"`
	Verdict       string      `json:"verdict"`
	Rule          string      `json:"rule"`
	Indicators    []Indicator `json:"indicators"`
	MissingInputs []string    `json:"missing_inputs,omitempty"`
	Reason        string      `json:"reason"`
}

// InefficiencyReport는 원인별 판정 묶음(P7 진단 결과)이다.
type InefficiencyReport struct {
	APIVersion   string          `json:"api_version"`
	TraceID      string          `json:"trace_id"`
	SnapshotID   string          `json:"snapshot_id"`
	Pod          string          `json:"pod"`
	Node         string          `json:"node"`
	RulesVersion string          `json:"rules_version"`
	EvaluatedAt  time.Time       `json:"evaluated_at"`
	Causes       []CauseJudgment `json:"causes"`
}

// Established는 성립한 원인 목록이다.
func (r *InefficiencyReport) Established() []string {
	var out []string
	for _, c := range r.Causes {
		if c.Verdict == VerdictEstablished {
			out = append(out, c.Cause)
		}
	}
	return out
}
