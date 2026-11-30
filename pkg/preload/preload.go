// Package preload는 확장 대상 노드에 데이터를 미리 적재하는 계획을 만든다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
//
// ORCHESTRATOR_PRELOAD_MODE 가 비어 있으면 아무 것도 하지 않는다.
// mock 은 기록만 한다. gluesys 는 조회·복사를 호출하지 않고 대기 사유만 돌려준다.
package preload

import "strings"

const (
	// EnvMode 는 off, mock, gluesys 중 하나다. 비어 있으면 off.
	EnvMode = "ORCHESTRATOR_PRELOAD_MODE"
	// AnnSource 는 데이터가 있는 노드다.
	AnnSource = "ai-storage/preload-source-node"
	// AnnTarget 는 확장으로 새로 받을 노드다.
	AnnTarget = "ai-storage/preload-target-node"
)

// Request 는 한 볼륨을 대상 노드에 미리 두는 계획이다.
type Request struct {
	Workload   string
	Namespace  string
	Volume     string
	SourceNode string
	TargetNode string
}

// Record 는 mock 이 남긴 계획 한 줄이다.
type Record struct {
	Request Request
	Status  string
}

// Run 은 모드에 따라 계획을 기록하거나 대기 사유를 돌려준다.
//
// status 가 빈 문자열이면 호출자가 로그를 남기지 않아도 된다.
func Run(mode string, req Request, sink *[]Record) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "off", "false", "0":
		return "", nil
	case "mock":
		if strings.TrimSpace(req.TargetNode) == "" || strings.TrimSpace(req.Volume) == "" {
			return "skipped: target node or volume is empty", nil
		}
		if sink != nil {
			*sink = append(*sink, Record{Request: req, Status: "mock"})
		}
		return "mock: recorded " + req.Namespace + "/" + req.Volume + " -> " + req.TargetNode, nil
	case "gluesys":
		return "글루시스 대기", nil
	default:
		return "", errMode(mode)
	}
}

type modeError string

func (e modeError) Error() string { return "unknown preload mode " + string(e) }

func errMode(mode string) error { return modeError(mode) }

// FromAnnotations 는 어노테이션에서 대상 노드를 읽고 Run 을 호출한다.
func FromAnnotations(mode, workload, namespace, volume string, ann map[string]string, sink *[]Record) (string, error) {
	req := Request{Workload: workload, Namespace: namespace, Volume: volume}
	if ann != nil {
		req.SourceNode = ann[AnnSource]
		req.TargetNode = ann[AnnTarget]
	}
	return Run(mode, req, sink)
}
