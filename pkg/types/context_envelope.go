// Package types는 ContextEnvelope 공통 전달 타입을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-01

package types

import "time"

// ContextEnvelopeV1은 워크로드 단계의 버전 관리 Context를 표현한다.
type ContextEnvelopeV1 struct {
	APIVersion         string           `json:"api_version"`
	ContextID          string           `json:"context_id"`
	Revision           int64            `json:"revision"`
	TraceID            string           `json:"trace_id"`
	Producer           ContextProducer  `json:"producer"`
	Scope              ContextScope     `json:"scope"`
	Workload           *ContextWorkload `json:"workload,omitempty"`
	StorageReady       *bool            `json:"storage_ready,omitempty"` // nil=미상(생산자가 모름). false로 바꾸지 않는다(스케줄러 P4 차단 근거)
	StorageSnapshotRef string           `json:"storage_snapshot_ref,omitempty"`
	Diagnosis          *Diagnosis       `json:"diagnosis,omitempty"`
	MatchResultRef     string           `json:"match_result_ref,omitempty"`
	ActionResultRef    string           `json:"action_result_ref,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
	ExpiresAt          time.Time        `json:"expires_at"`
}

// ContextProducer는 Context를 생성한 서비스와 버전을 표현한다.
type ContextProducer struct {
	Service string `json:"service"`
	Version string `json:"version"`
}

// ContextScope는 Context의 run/stage 조회 범위를 표현한다.
// PodUID는 하위호환을 위해 유지하되, 워크로드 식별의 정본은 Workload.PodUID다.
type ContextScope struct {
	Namespace string `json:"namespace"`
	RunID     string `json:"run_id"`
	StageID   string `json:"stage_id"`
	PodUID    string `json:"pod_uid,omitempty"`
}

// ContextWorkload는 Context가 가리키는 워크로드 객체 식별자다(스펙 §4.2).
// pod_uid의 정본이며 Scope.PodUID와 중복 시 이 값을 사용한다.
type ContextWorkload struct {
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
	PodName   string `json:"pod_name,omitempty"`
	PodUID    string `json:"pod_uid,omitempty"`
}

// Diagnosis는 병목 원인 판정 결과를 표현한다.
type Diagnosis struct {
	PrimaryCause    string   `json:"primary_cause"`
	Confidence      float64  `json:"confidence"`
	ReasonCode      string   `json:"reason_code,omitempty"`
	SecondaryCauses []string `json:"secondary_causes,omitempty"`
}
