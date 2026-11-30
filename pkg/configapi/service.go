// Package configapi 는 운영 설정(판별 규칙·계층 매핑·웹훅 매핑·플러그인 가중치·실행 조건)을
// 한 창구로 조회·검증·변경한다(요구사항 INT-07).
//
// 설계 원칙
//   - 쓰기 경로는 한 방향이다: API → ConfigMap/CR → (마운트·informer) → 모듈.
//     API 가 모듈 메모리를 직접 고치지 않으므로, API 가 죽어도 설정은 살아 있고 재시작 뒤에도 같은 값이 온다.
//   - 조회는 "모듈이 실제로 쓰는 값"을 돌려준다. 읽을 수 없는 값(웹훅 이미지 내장본)은 없는 척하지 않고
//     읽을 수 없다고 말한다 — 지어낸 기본값을 돌려주지 않는다.
//   - 검증은 모듈의 실제 로더와 같은 함수를 쓴다(metrics.ParseInefficiencyRules, tier.ParseMapping).
//   - 플러그인 가중치는 끝까지 읽기 전용이다. 실증 KPI #7(노드 선정 시간) 공인값이 가중치에 걸려 있다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-11-13
package configapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"

	"gopkg.in/yaml.v3"
)

// ErrUnknownResource 는 목록에 없는 리소스 이름이다(임의 경로·임의 ConfigMap 쓰기를 막는다).
var ErrUnknownResource = errors.New("unknown config resource")

// ErrReadOnly 는 읽기 전용(보호) 리소스를 바꾸려 할 때다.
var ErrReadOnly = errors.New("config resource is read-only")

// 리소스 이름(고정 목록).
const (
	ResInefficiencyRules  = "inefficiency-rules"
	ResTierMapping        = "tier-mapping"
	ResWebhookTierRules   = "webhook-tier-rules"
	ResPluginWeights      = "plugin-weights"
	ResExecutionCondition = "execution-conditions"

	// EnvOverlayDir 는 변경 저장소(ConfigMap)가 마운트된 디렉터리다.
	EnvOverlayDir = "CONFIG_API_OVERLAY_DIR"
	// DefaultOverlayDir 는 그 기본 경로다(차트가 optional 로 마운트하므로 없을 수 있다).
	DefaultOverlayDir = "/etc/ai-storage-config"
)

// EffectivePath 는 기동 시 적재가 읽어야 하는 경로다(마운트된 저장소 파일 우선, 없으면 이미지 기본값).
// 설정 API 조회와 기동 적재가 서로 다른 파일을 보지 않게 하려면 둘 다 이 함수를 쓴다.
func EffectivePath(getenv func(string) string, resource string) string {
	s := NewService(nil, getenv)
	r, ok := s.resource(resource)
	if !ok {
		return ""
	}
	if r.OverlayPath != "" {
		if _, err := os.Stat(r.OverlayPath); err == nil {
			return r.OverlayPath
		}
	}
	return r.FilePath
}

// Backend 는 설정이 실제로 놓인 곳을 읽는다(파일·ConfigMap·CR). 테스트는 이 인터페이스를 흉내낸다.
type Backend interface {
	ReadFile(path string) ([]byte, error)
	ReadConfigMap(ctx context.Context, namespace, name string) (data map[string]string, found bool, err error)
	ReadCR(ctx context.Context, namespace, name string) (body []byte, found bool, err error)
}

// Resource 는 설정 1종의 메타데이터다.
type Resource struct {
	Name   string
	Module string
	// Kind: file(마운트된 ConfigMap 파일) | configmap | cr
	Kind string
	// FilePath 는 Kind=file 일 때 이미지 안 기본값 경로다(ConfigMap 이 없을 때 쓰는 값).
	FilePath string
	// OverlayPath 는 변경 저장소(ConfigMap)가 파드에 마운트된 경로다. 그 파일이 있으면 그것이 정본이다.
	OverlayPath string
	// Namespace/ObjectName/Key 는 변경 대상 저장소다(Kind=file 도 변경은 ConfigMap 에 쓴다).
	Namespace  string
	ObjectName string
	Key        string
	// Writable=false 면 변경 불가. Protected 는 그 사유(비어 있지 않으면 PUT 403).
	Writable  bool
	Protected string
}

// Snapshot 은 리소스 1종의 현재 상태다. Body 는 목록에서는 비운다.
type Snapshot struct {
	Resource   string `json:"resource"`
	Module     string `json:"module"`
	Kind       string `json:"kind"`
	Source     string `json:"source"`
	SHA256     string `json:"sha256,omitempty"`
	ETag       string `json:"etag,omitempty"`
	Version    string `json:"version,omitempty"`
	Body       string `json:"body,omitempty"`
	Note       string `json:"note,omitempty"`
	Writable   bool   `json:"writable"`
	Protected  string `json:"protected,omitempty"`
	StorageRef string `json:"storage_ref,omitempty"`
}

// Service 는 리소스 목록과 백엔드를 묶는다.
type Service struct {
	be        Backend
	getenv    func(string) string
	resources []Resource
	writer    Writer
	recorder  Recorder
	// Logf 는 로그 함수다(비면 log.Printf).
	Logf func(string, ...interface{})
}

func (s *Service) logf(format string, args ...interface{}) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func envOr(getenv func(string) string, key, def string) string {
	if getenv == nil {
		return def
	}
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}

// NewService 는 환경변수로 리소스 위치를 정한다(모듈이 쓰는 것과 같은 변수).
func NewService(be Backend, getenv func(string) string) *Service {
	if getenv == nil {
		getenv = os.Getenv
	}
	orchNS := envOr(getenv, "CONFIG_API_ORCHESTRATOR_NAMESPACE", "kube-system")
	orchCM := envOr(getenv, "CONFIG_API_ORCHESTRATOR_CONFIGMAP", "ai-storage-orchestrator-rules")
	ketiNS := envOr(getenv, "CONFIG_API_WEBHOOK_NAMESPACE", "keti")
	webhookCM := envOr(getenv, "CONFIG_API_WEBHOOK_CONFIGMAP", "ai-storage-webhook-tier-rules")
	policyCM := strings.TrimSpace(getenv("POLICY_RUNTIME_CONFIG_MAP"))
	// 정책 엔진이 도는 네임스페이스다(두 쪽이 같은 환경변수 이름을 쓴다). 기본값은 설치 기본 위치.
	policyNS := envOr(getenv, "POLICY_RUNTIME_CONFIG_NAMESPACE", "apollo")
	weightsNS := envOr(getenv, "CONFIG_API_WEIGHTS_NAMESPACE", "keti")
	weightsName := envOr(getenv, "CONFIG_API_WEIGHTS_NAME", "ai-storage-config")
	// 변경 저장소가 파드에 마운트되는 디렉터리(차트가 ConfigMap 을 optional 로 마운트한다).
	overlayDir := envOr(getenv, EnvOverlayDir, DefaultOverlayDir)

	return &Service{be: be, getenv: getenv, resources: []Resource{
		{
			Name: ResInefficiencyRules, Module: "ai-storage-orchestrator", Kind: "file",
			FilePath:    envOr(getenv, "INEFFICIENCY_RULES_PATH", "/configs/inefficiency-rules-v1.yaml"),
			OverlayPath: filepath.Join(overlayDir, "inefficiency-rules-v1.yaml"),
			Namespace:   orchNS, ObjectName: orchCM, Key: "inefficiency-rules-v1.yaml", Writable: true,
		},
		{
			Name: ResTierMapping, Module: "ai-storage-orchestrator", Kind: "file",
			FilePath:    envOr(getenv, "TIER_MAPPING_PATH", "/configs/tier-mapping-v1.yaml"),
			OverlayPath: filepath.Join(overlayDir, "tier-mapping-v1.yaml"),
			Namespace:   orchNS, ObjectName: orchCM, Key: "tier-mapping-v1.yaml", Writable: true,
		},
		{
			Name: ResWebhookTierRules, Module: "ai-storage-webhook", Kind: "configmap",
			Namespace: ketiNS, ObjectName: webhookCM, Key: "tier-rules-v1.yaml", Writable: true,
		},
		{
			Name: ResPluginWeights, Module: "ai-storage-scheduler", Kind: "cr",
			Namespace: weightsNS, ObjectName: weightsName, Writable: false,
			Protected: "KPI #7(노드 선정 시간) 공인값이 플러그인 가중치에 걸려 있어 이 API 로는 바꿀 수 없다",
		},
		{
			Name: ResExecutionCondition, Module: "orchestration-policy-engine", Kind: "configmap",
			Namespace: policyNS, ObjectName: policyCM, Key: "policy.json", Writable: true,
		},
	}}
}

// Resources 는 리소스 메타데이터 목록이다(쓰기 경로가 쓴다).
func (s *Service) Resources() []Resource { return s.resources }

func (s *Service) resource(name string) (Resource, bool) {
	for _, r := range s.resources {
		if r.Name == name {
			return r, true
		}
	}
	return Resource{}, false
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Get 은 리소스 1종의 현재 상태를 읽는다. 값을 읽을 수 없는 경우도 에러가 아니라 Source=absent 로 말한다.
func (s *Service) Get(ctx context.Context, name string) (Snapshot, error) {
	r, ok := s.resource(name)
	if !ok {
		return Snapshot{}, ErrUnknownResource
	}
	snap := Snapshot{Resource: r.Name, Module: r.Module, Kind: r.Kind, Writable: r.Writable, Protected: r.Protected}
	if r.ObjectName != "" {
		snap.StorageRef = r.Namespace + "/" + r.ObjectName
		if r.Key != "" {
			snap.StorageRef += "#" + r.Key
		}
	}
	switch r.Kind {
	case "file":
		path := r.FilePath
		var b []byte
		var err error
		// 마운트된 저장소 파일이 있으면 그것이 정본이다(없으면 이미지 안 기본값).
		if r.OverlayPath != "" {
			if ob, oerr := s.be.ReadFile(r.OverlayPath); oerr == nil {
				path, b, err = r.OverlayPath, ob, nil
			} else {
				b, err = s.be.ReadFile(path)
			}
		} else {
			b, err = s.be.ReadFile(path)
		}
		if err != nil {
			snap.Source = "absent"
			snap.Note = fmt.Sprintf("%s 를 읽을 수 없다(%v). 이 모듈은 이미지 안 기본값으로 뜬 상태일 수 있다", path, err)
			return snap, nil
		}
		snap.Source = "file:" + path
		snap.Body = string(b)
		snap.SHA256 = sum(b)
		snap.ETag = snap.SHA256
		snap.Version = s.versionOf(r.Name, b)
		// 변경 대상 ConfigMap 과 마운트 파일이 다르면 반영 대기 중이다(kubelet 전파 지연).
		if data, found, err := s.be.ReadConfigMap(ctx, r.Namespace, r.ObjectName); err == nil && found {
			if v, ok := data[r.Key]; ok && sum([]byte(v)) != snap.SHA256 {
				snap.Note = "저장소(" + snap.StorageRef + ")와 마운트 파일이 다르다 — 반영 대기"
			}
		}
	case "configmap":
		if r.ObjectName == "" {
			snap.Source = "absent"
			snap.Note = "저장소 이름이 설정되지 않았다(기능 꺼짐 = 모듈 기본 동작 그대로)"
			return snap, nil
		}
		data, found, err := s.be.ReadConfigMap(ctx, r.Namespace, r.ObjectName)
		if err != nil {
			snap.Source = "unknown"
			snap.Note = fmt.Sprintf("%s 를 읽지 못했다: %v", snap.StorageRef, err)
			return snap, nil
		}
		if !found {
			snap.Source = s.absentSource(r.Name)
			snap.Note = s.absentNote(r.Name, snap.StorageRef)
			return snap, nil
		}
		v, ok := data[r.Key]
		if !ok {
			snap.Source = "absent"
			snap.Note = snap.StorageRef + " 에 그 키가 없다"
			return snap, nil
		}
		snap.Source = "configmap:" + snap.StorageRef
		snap.Body = v
		snap.SHA256 = sum([]byte(v))
		snap.ETag = snap.SHA256
		snap.Version = s.versionOf(r.Name, []byte(v))
	case "cr":
		b, found, err := s.be.ReadCR(ctx, r.Namespace, r.ObjectName)
		if err != nil || !found {
			snap.Source = "code-default"
			snap.Note = "AIStorageConfig CR 이 없다 — 스케줄러가 코드 기본 가중치로 동작한다(CR 을 만들면 KPI #7 점수가 바뀔 수 있다)"
			return snap, nil
		}
		snap.Source = "cr:" + snap.StorageRef
		snap.Body = string(b)
		snap.SHA256 = sum(b)
		snap.ETag = snap.SHA256
	}
	return snap, nil
}

func (s *Service) absentSource(name string) string {
	if name == ResWebhookTierRules {
		return "embedded"
	}
	return "absent"
}

func (s *Service) absentNote(name, ref string) string {
	if name == ResWebhookTierRules {
		return "ConfigMap(" + ref + ")이 없어 웹훅이 이미지 내장본으로 동작한다. 내장본 본문은 웹훅 이미지 안에 있어 이 API 로는 읽을 수 없다"
	}
	return ref + " 가 없다(기능 꺼짐 = 모듈 기본 동작 그대로)"
}

// versionOf 는 본문에서 version 값을 뽑는다(실패하면 빈 문자열 — 지어내지 않는다).
func (s *Service) versionOf(name string, b []byte) string {
	switch name {
	case ResInefficiencyRules:
		if r, err := metrics.ParseInefficiencyRules(b, name); err == nil {
			return r.Version
		}
	case ResTierMapping:
		if m, err := tier.ParseMapping(b, name); err == nil {
			return m.Version
		}
	case ResWebhookTierRules:
		var cfg struct {
			Version string `yaml:"version"`
		}
		if err := yaml.Unmarshal(b, &cfg); err == nil {
			return cfg.Version
		}
	}
	return ""
}

// List 는 리소스 전체의 현재 상태를 본문 없이 돌려준다.
func (s *Service) List(ctx context.Context) []Snapshot {
	out := make([]Snapshot, 0, len(s.resources))
	for _, r := range s.resources {
		snap, err := s.Get(ctx, r.Name)
		if err != nil {
			continue
		}
		snap.Body = ""
		out = append(out, snap)
	}
	return out
}

// Validate 는 본문을 모듈의 실제 기준으로 검사한다(쓰지 않는다).
// 웹훅 매핑은 구조만 본다 — 최종 판정은 웹훅이 다시 읽을 때 하며, 거부되면 이력에 rejected 로 남는다.
func (s *Service) Validate(name string, body []byte) error {
	r, ok := s.resource(name)
	if !ok {
		return ErrUnknownResource
	}
	if !r.Writable {
		return fmt.Errorf("%w: %s", ErrReadOnly, r.Protected)
	}
	switch name {
	case ResInefficiencyRules:
		_, err := metrics.ParseInefficiencyRules(body, name)
		return err
	case ResTierMapping:
		_, err := tier.ParseMapping(body, name)
		return err
	case ResWebhookTierRules:
		return validateWebhookTierRules(body)
	case ResExecutionCondition:
		return validateExecutionConditions(body)
	}
	return ErrUnknownResource
}

var webhookTiers = map[string]bool{"NVME": true, "HDD": true}

func validateWebhookTierRules(body []byte) error {
	var cfg struct {
		Version     string `yaml:"version"`
		DefaultTier string `yaml:"default_tier"`
		Rules       []struct {
			ID   string `yaml:"id"`
			Tier string `yaml:"tier"`
		} `yaml:"rules"`
	}
	if err := yaml.Unmarshal(body, &cfg); err != nil {
		return fmt.Errorf("webhook tier rules parse: %w", err)
	}
	if strings.TrimSpace(cfg.Version) == "" {
		return errors.New("webhook tier rules: version required")
	}
	if !webhookTiers[strings.ToUpper(cfg.DefaultTier)] {
		return fmt.Errorf("webhook tier rules: default_tier %q must be NVME or HDD", cfg.DefaultTier)
	}
	if len(cfg.Rules) == 0 {
		return errors.New("webhook tier rules: at least one rule required")
	}
	for i, rule := range cfg.Rules {
		if strings.TrimSpace(rule.ID) == "" {
			return fmt.Errorf("webhook tier rules: rule[%d] id required", i)
		}
		if !webhookTiers[strings.ToUpper(rule.Tier)] {
			return fmt.Errorf("webhook tier rules: rule %s tier %q must be NVME or HDD", rule.ID, rule.Tier)
		}
	}
	return nil
}

var policyTiers = map[string]bool{"nvme": true, "ssd": true, "hdd": true, "s3": true}

// validateExecutionConditions 는 정책 엔진 문서(policy.json)를 검사한다.
// 정책 엔진의 runtimeconfig 와 같은 기준이다: 모르는 항목·모르는 계층은 거부한다.
func validateExecutionConditions(body []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return fmt.Errorf("execution conditions parse: %w", err)
	}
	known := map[string]bool{"classificationRules": true, "tierMapping": true, "weights": true, "executionConditions": true}
	for k := range raw {
		if !known[k] {
			return fmt.Errorf("execution conditions: unknown field %q", k)
		}
	}
	var doc struct {
		ClassificationRules []struct {
			Name  string `json:"name"`
			Match string `json:"match"`
			Tier  string `json:"tier"`
		} `json:"classificationRules"`
		TierMapping         map[string]string  `json:"tierMapping"`
		Weights             map[string]float64 `json:"weights"`
		ExecutionConditions map[string]bool    `json:"executionConditions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("execution conditions parse: %w", err)
	}
	for i, r := range doc.ClassificationRules {
		if strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Match) == "" {
			return fmt.Errorf("execution conditions: classificationRules[%d] needs name and match", i)
		}
		if !policyTiers[strings.ToLower(r.Tier)] {
			return fmt.Errorf("execution conditions: classificationRules[%d] tier %q unknown", i, r.Tier)
		}
	}
	for k, v := range doc.TierMapping {
		if !policyTiers[strings.ToLower(v)] {
			return fmt.Errorf("execution conditions: tierMapping[%s] tier %q unknown", k, v)
		}
	}
	return nil
}
