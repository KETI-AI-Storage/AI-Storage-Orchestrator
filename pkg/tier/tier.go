// Package tier는 PVC/경로 → 풀 → 티어 판정(읽기)과 티어 지정·이동(쓰기)을 provider로 분리한다.
// 실증 환경은 Lustre 단일 네임스페이스의 OST 풀(nvmepool=Tier1/NVMe, coldpool=Tier2/HDD)이므로
// 티어는 노드 속성이 아니라 PVC·경로의 속성이다. provider: synthetic(4.80) / lustre(lfs) / gluesys(API 스텁).
//
// Author: 미정 <미정>
// Created: 2026-10-08
package tier

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Tier는 실증 2티어 판정값이다.
type Tier string

const (
	Tier1    Tier = "Tier1"
	Tier2    Tier = "Tier2"
	Unmapped Tier = "unmapped" // 매핑에 축약 규칙(fold_pool)만 있는 계층. v2.10 2티어 매핑에는 없음(이전 버전 PV 라벨 호환)
	Unknown  Tier = "unknown"  // 티어 근거 없음
)

// provider 출처(tier_source).
const (
	SourceSynthetic = "synthetic"
	SourceLustre    = "lustre"
	SourceGluesys   = "gluesys"
)

// PV 라벨 키(실증에서는 lfs getstripe 결과로, 4.80에서는 synthetic provider가 채운다).
const (
	LabelTier    = "keti.apollo/storage-tier"
	LabelPool    = "keti.apollo/pool"
	LabelSource  = "keti.apollo/tier-source"
	LabelLogical = "keti.apollo/logical-tier"
)

// 이동 상태.
const (
	StatusDryRun     = "dry-run"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
	StatusNoop       = "noop"
	StatusRejected   = "rejected"   // 이동 요청 비활성(disabled)으로 거부
	StatusUnverified = "unverified" // 요청은 전달됐으나 이동 이력으로 완료 미확인(타임아웃)
)

// ErrNotImplemented는 해당 provider에 호출 경로가 없음을 나타낸다.
var ErrNotImplemented = errors.New("tier provider not implemented")

// LogicalRule은 논리 계층 하나(v2.10: NVME/HDD)의 풀·티어 규칙이다.
type LogicalRule struct {
	Tier     Tier   `json:"tier"`
	Pool     string `json:"pool,omitempty"`
	FoldPool string `json:"fold_pool,omitempty"`
}

// Mapping은 configs/tier-mapping-v1.yaml(내용 버전 tier-mapping-v2, 2티어)이다.
type Mapping struct {
	Version    string                 `json:"version"`
	Pools      map[string]Tier        `json:"pools"`
	Logical    map[string]LogicalRule `json:"logical"`
	Aliases    map[string]string      `json:"aliases"`
	FoldReason string                 `json:"fold_reason"`
}

// LoadMapping은 매핑 파일을 읽는다. 파일이 없거나 형식이 틀리면 에러다(조용한 기본값 없음).
func LoadMapping(path string) (*Mapping, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("tier mapping: %w", err)
	}
	return ParseMapping(b, path)
}

// ParseMapping은 매핑 본문을 검사한다(설정 API 의 검증도 같은 함수를 쓴다 — 판정 기준은 한 곳에만).
// origin은 에러 문구에 쓰는 출처 표시(파일 경로·ConfigMap 이름)다.
func ParseMapping(b []byte, origin string) (*Mapping, error) {
	var m Mapping
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("tier mapping parse: %w", err)
	}
	if m.Version == "" || len(m.Pools) == 0 || len(m.Logical) == 0 {
		return nil, fmt.Errorf("tier mapping %s: version/pools/logical required", origin)
	}
	return &m, nil
}

// Normalize는 SC 파라미터/라벨의 티어 표기(NVME/HDD, 레거시 L1~S3·storage-l*·burst/archive/...)를
// 논리 계층(NVME/HDD)으로 바꾼다. 대소문자 무시. 목록에 없는 값은 ""(판정 불가)다.
func (m *Mapping) Normalize(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if _, ok := m.Logical[strings.ToUpper(v)]; ok {
		return strings.ToUpper(v)
	}
	for k, a := range m.Aliases {
		if strings.EqualFold(k, v) {
			return a
		}
	}
	return ""
}

// ForRead는 논리 계층의 판정 결과(읽기)다. fold 규칙만 있는 계층(v2.10 매핑에는 없음)은 unmapped와 사유.
func (m *Mapping) ForRead(logical string) (Tier, string, string) {
	r, ok := m.Logical[logical]
	if !ok {
		return Unknown, "", "매핑 규칙에 없는 계층 " + logical
	}
	if r.Tier == Unmapped {
		return Unmapped, "", fmt.Sprintf("%s: 실증 환경에 해당 계층 없음(판정 unmapped, 쓰기 시 %s로 축약)", logical, r.FoldPool)
	}
	return r.Tier, r.Pool, ""
}

// ForWrite는 쓰기(지정·이동) 대상 풀·티어와 fold 사유다.
func (m *Mapping) ForWrite(target string) (string, Tier, string, error) {
	logical := m.Normalize(target)
	if logical == "" {
		// Tier1/Tier2 또는 풀 이름을 직접 지정한 경우
		for pool, t := range m.Pools {
			if strings.EqualFold(target, string(t)) || strings.EqualFold(target, pool) {
				return pool, t, "", nil
			}
		}
		return "", Unknown, "", fmt.Errorf("unknown target tier %q", target)
	}
	r := m.Logical[logical]
	if r.Tier == Unmapped {
		if r.FoldPool == "" {
			return "", Unknown, "", fmt.Errorf("%s has no fold pool", logical)
		}
		return r.FoldPool, m.Pools[r.FoldPool], fmt.Sprintf("%s→%s(%s): %s", logical, r.FoldPool, m.Pools[r.FoldPool], m.FoldReason), nil
	}
	return r.Pool, r.Tier, "", nil
}

// TierOfPool은 풀 이름의 티어다(lustre provider).
func (m *Mapping) TierOfPool(pool string) (Tier, bool) {
	t, ok := m.Pools[strings.TrimSpace(pool)]
	return t, ok
}

// Reading은 PVC 하나의 티어 판정 결과다.
type Reading struct {
	Namespace, PVC, PV, StorageClass string
	Path                             string // PV 백엔드 경로(실증 provider는 이 경로를 lfs getstripe에 넘긴다)
	LogicalTier                      string
	Tier                             Tier
	Pool                             string
	Source                           string // tier_source
	Basis                            string // 판정 근거(pv-label / storageclass-param / lfs-getstripe)
	Reason                           string // unmapped/unknown 사유
}

// PVCRef는 namespace/name 쌍이다.
type PVCRef struct{ Namespace, Name string }

// Reader는 현재 티어 판정(읽기) 인터페이스다.
type Reader interface {
	ResolvePVC(ctx context.Context, namespace, pvc string) (Reading, error)
}

// MoveRequest는 티어 지정·이동 요청이다. Execute=false(기본)면 dry-run.
type MoveRequest struct {
	Namespace, PVC string
	Target         string // NVME/HDD(레거시 L1~S3·storage-l* 포함), Tier1/Tier2, 또는 풀 이름
	Trigger        string
	Execute        bool
}

// MoveRecord는 규격 '계층 이동 이력'(migration_id, path, from/to_tier, trigger, started/finished_at, status)이다.
type MoveRecord struct {
	MigrationID string    `json:"migration_id"`
	Namespace   string    `json:"namespace"`
	PVC         string    `json:"pvc"`
	Path        string    `json:"path"`
	FromTier    Tier      `json:"from_tier"`
	ToTier      Tier      `json:"to_tier"`
	FromPool    string    `json:"from_pool,omitempty"`
	ToPool      string    `json:"to_pool,omitempty"`
	Trigger     string    `json:"trigger"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
	Status      string    `json:"status"`
	Source      string    `json:"tier_source"`
	FoldNote    string    `json:"fold_note,omitempty"`
	Note        string    `json:"note,omitempty"`
	Commands    []string  `json:"commands,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// Writer는 티어 지정·이동(쓰기) 인터페이스다.
type Writer interface {
	Move(ctx context.Context, req MoveRequest) (MoveRecord, error)
}

// HistoryStore는 이동 이력 저장소다.
type HistoryStore interface {
	Record(ctx context.Context, rec MoveRecord) error
}

func newMigrationID(ns, pvc string, at time.Time) string {
	return fmt.Sprintf("tiermove-%s-%s-%d", ns, pvc, at.UnixNano())
}
