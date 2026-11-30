// Package operatorhistory 는 오퍼레이터 실행 이력을 워크로드 식별자로 남긴다.
//
// 경로가 비어 있으면 이 프로세스 안에서만 조회된다. 경로가 있으면 재시작 후에도 남는다.
//
// Author: 미정 <미정@keti.re.kr>
// Created: 2026-10-30
package operatorhistory

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"time"
)

var shared struct {
	once sync.Once
	s    *Store
}

// Shared 는 프로세스 공용 이력이다. ORCHESTRATOR_OPERATOR_HISTORY_PATH 가 있으면 파일에 남긴다.
func Shared() *Store {
	shared.once.Do(func() {
		s, err := Open(os.Getenv(EnvPath))
		if err != nil {
			s, _ = Open("")
		}
		shared.s = s
	})
	return shared.s
}

// EnvPath 가 비어 있으면 파일을 만들지 않는다.
const EnvPath = "ORCHESTRATOR_OPERATOR_HISTORY_PATH"

// Entry 는 워크로드 하나의 실행 결과다.
type Entry struct {
	WorkloadID string `json:"workload_id"`
	Namespace  string `json:"namespace"`
	Action     string `json:"action"`
	Result     string `json:"result"`
	Reason     string `json:"reason,omitempty"`
	Node       string `json:"node,omitempty"`
	// ExecutionCondition 은 이 실행을 연 조건이다. 비어 있으면 조건이 기록되지 않았다.
	ExecutionCondition string `json:"execution_condition,omitempty"`
	// JudgmentBasis 는 성공·실패를 그렇게 본 근거다.
	JudgmentBasis string `json:"judgment_basis,omitempty"`
	// RolledBack 은 롤백을 수행했는지다. nil 이면 옛 줄이라 알 수 없다.
	RolledBack *bool     `json:"rolled_back,omitempty"`
	At         time.Time `json:"at"`
}

// Store 는 실행 이력이다.
type Store struct {
	mu   sync.Mutex
	path string
	rows []Entry
}

// Open 은 경로의 기존 줄을 읽는다. path 가 비어 있으면 메모리만 쓴다.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	if path == "" {
		return s, nil
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.WorkloadID == "" {
			continue
		}
		s.rows = append(s.rows, e)
	}
	return s, sc.Err()
}

// Record 는 이력을 붙인다. 파일이 있으면 같은 내용이 디스크에도 남는다.
func (s *Store) Record(e Entry) {
	if s == nil || e.WorkloadID == "" {
		return
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, e)
	if s.path == "" {
		return
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

// ByWorkload 은 식별자가 같은 이력을 기록 순으로 돌려준다.
func (s *Store) ByWorkload(id string) []Entry {
	if s == nil || id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Entry
	for _, e := range s.rows {
		if e.WorkloadID == id {
			out = append(out, e)
		}
	}
	return out
}
