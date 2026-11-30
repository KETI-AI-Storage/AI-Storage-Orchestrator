package config

import (
	"fmt"
	"log"
	"os"
	"strings"

	"sigs.k8s.io/yaml"
)

// envConfigPath 는 config.yaml 경로를 덮어쓰는 환경변수 이름이다.
const envConfigPath = "ORCHESTRATOR_CONFIG"

// defaultConfigPath 는 ConfigMap 이 마운트되는 표준 경로다.
// WHY: deployments/cluster-orchestrator.yaml 가 ConfigMap 을 /etc/orchestrator 에
//
//	readOnly 로 마운트한다. 환경변수 미지정 시 이 경로를 사용한다.
const defaultConfigPath = "/etc/orchestrator/config.yaml"

// Config 는 config.yaml 의 루트 구조다.
//
// WHY: migration/metrics/logging 섹션은 아직 코드에서 읽지 않으므로 의도적으로 생략한다.
//
//	sigs.k8s.io/yaml 은 매핑되지 않은 키를 무시하므로 다른 섹션이 함께 있어도 안전하다.
type Config struct {
	Provisioning ProvisioningConfig `json:"provisioning"`
}

// ProvisioningConfig 는 정규 tier(NVME/HDD, v2.10 2티어 계약) → 실제 K8s StorageClass 이름 매핑을 담는다.
//
// WHY: 기존엔 tier→SC 매핑이 Go 소스에 하드코딩(storage-l1..s3)돼 있어 SC 명명이 바뀌면
//
//	재빌드가 필요했다. 이 매핑을 ConfigMap 으로 빼면 ConfigMap 만 수정하고 재시작하면 된다.
type ProvisioningConfig struct {
	// DefaultStorageClass 는 tier 를 정하지 못했을 때 쓰는 설정 기본 SC 다(조용한 HDD 하강 아님).
	DefaultStorageClass string `json:"default_storage_class"`
	// TierStorageClasses 는 정규 tier(NVME/HDD) → SC 이름 매핑이다.
	TierStorageClasses map[string]string `json:"tier_storage_classes"`
}

// 정규 티어 값(v2.10 2티어 계약: selected-tier·required_tier·SC parameters.tier 공통).
const (
	TierNVME = "NVME"
	TierHDD  = "HDD"
)

// legacyTierNames 는 2티어 계약의 레거시 정규화 목록이다(소문자 키, 대소문자 무시 비교).
var legacyTierNames = map[string]string{
	"nvme": TierNVME, "l1": TierNVME, "l2": TierNVME, "storage-l1": TierNVME, "storage-l2": TierNVME,
	"burst": TierNVME, "cache": TierNVME, "performance": TierNVME,
	"storage-burst": TierNVME, "storage-cache": TierNVME, "storage-performance": TierNVME,
	"storage-nvme": TierNVME, "ssd": TierNVME, "fast": TierNVME, "ultra-fast": TierNVME,
	"hdd": TierHDD, "l3": TierHDD, "s3": TierHDD, "storage-l3": TierHDD, "storage-s3": TierHDD,
	"capacity": TierHDD, "archive": TierHDD, "storage-capacity": TierHDD, "storage-archive": TierHDD,
	"storage-hdd": TierHDD, "cold": TierHDD,
}

// NormalizeTier 는 tier 표기(NVME/HDD, 레거시 L1~S3·storage-l*·별칭)를 정규 값 NVME/HDD 로 바꾼다.
// 목록에 없는 값은 ""(판정 불가)이며 HDD 로 떨어뜨리지 않는다.
func NormalizeTier(raw string) string {
	return legacyTierNames[strings.ToLower(strings.TrimSpace(raw))]
}

// DefaultProvisioningConfig 는 ConfigMap 부재(optional:true) 시 사용할 빌트인 기본값이다.
//
// WHY: 2티어 계약의 SC 2종(storage-nvme/storage-hdd)에 맞춘 기본값. default 는 storage-nvme.
func DefaultProvisioningConfig() ProvisioningConfig {
	return ProvisioningConfig{
		DefaultStorageClass: "storage-nvme",
		TierStorageClasses: map[string]string{
			TierNVME: "storage-nvme",
			TierHDD:  "storage-hdd",
		},
	}
}

// MergeTierStorageClasses 는 설정의 tier→SC 항목을 dst 에 덮어쓴다. 키는 정규 값(NVME/HDD,
// 대소문자 무시)만 받는다. 레거시 4티어 키(L1~S3)·모르는 키는 사유를 남기고 건너뛴다.
// WHY: 레거시 키를 NVME/HDD 로 접으면 L1/L2 처럼 같은 티어로 충돌하고, 새 PVC 가 레거시 SC 를
//
//	다시 쓰게 된다(2티어 계약 2단계: 새 PVC 는 새 이름).
func MergeTierStorageClasses(dst, src map[string]string) {
	for tier, sc := range src {
		key := strings.ToUpper(strings.TrimSpace(tier))
		if key == "" || strings.TrimSpace(sc) == "" {
			continue
		}
		if key != TierNVME && key != TierHDD {
			log.Printf("[config] provisioning.tier_storage_classes: %q는 정규 tier(NVME/HDD)가 아니어서 무시(sc=%q)", tier, sc)
			continue
		}
		dst[key] = sc
	}
}

// CanonicalDefaultStorageClass 는 default SC 가 레거시 티어 이름(storage-l2 등)이면 같은 티어의 2티어 SC 로 바꾼다.
// WHY: v2.9 ConfigMap 이 남은 채 업그레이드하면 새 PVC 가 레거시 SC 로 가고(계약 2단계 위반), 레거시 SC 정리도 막힌다.
//
//	티어로 정규화되지 않는 기관 고유 SC 이름은 운영자 선택이므로 그대로 둔다.
func CanonicalDefaultStorageClass(dsc string, tierMap map[string]string) string {
	dsc = strings.TrimSpace(dsc)
	tier := NormalizeTier(dsc)
	if tier == "" {
		return dsc
	}
	if canon := tierMap[tier]; canon != "" && canon != dsc {
		log.Printf("[config] provisioning.default_storage_class %q는 레거시 이름 — 2티어 %s의 %q로 사용", dsc, tier, canon)
		return canon
	}
	return dsc
}

// ResolvePath 는 환경변수(ORCHESTRATOR_CONFIG) 우선, 없으면 기본 마운트 경로를 반환한다.
func ResolvePath() string {
	if p := strings.TrimSpace(os.Getenv(envConfigPath)); p != "" {
		return p
	}
	return defaultConfigPath
}

// Load 는 주어진 경로의 YAML 을 읽어 빌트인 기본값 위에 부분 병합(override)한다.
//
// WHY: ConfigMap 은 optional 이므로 파일이 없으면 에러가 아니라 "기본값 사용"이 정답이다.
//
//	또한 파일이 일부 키만 정의해도 그 키만 덮어쓰고 나머지는 기본값을 유지해, 운영자가
//	매핑 일부만 바꿔도 안전하게 동작한다.
func Load(path string) (*Config, error) {
	cfg := &Config{Provisioning: DefaultProvisioningConfig()}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var fileCfg Config
	if err := yaml.Unmarshal(data, &fileCfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	if strings.TrimSpace(fileCfg.Provisioning.DefaultStorageClass) != "" {
		cfg.Provisioning.DefaultStorageClass = fileCfg.Provisioning.DefaultStorageClass
	}
	MergeTierStorageClasses(cfg.Provisioning.TierStorageClasses, fileCfg.Provisioning.TierStorageClasses)
	cfg.Provisioning.DefaultStorageClass = CanonicalDefaultStorageClass(cfg.Provisioning.DefaultStorageClass, cfg.Provisioning.TierStorageClasses)
	return cfg, nil
}

// LoadDefault 는 ResolvePath() 가 정한 경로에서 설정을 로드한다.
func LoadDefault() (*Config, error) {
	return Load(ResolvePath())
}
