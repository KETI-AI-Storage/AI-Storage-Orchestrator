package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// 파일이 없으면 에러가 아니라 빌트인 기본값을 돌려줘야 한다(ConfigMap optional).
func TestLoad_DefaultsWhenMissing(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	assert.NoError(t, err)
	assert.Equal(t, "storage-nvme", cfg.Provisioning.DefaultStorageClass)
	assert.Equal(t, "storage-nvme", cfg.Provisioning.TierStorageClasses["NVME"])
	assert.Equal(t, "storage-hdd", cfg.Provisioning.TierStorageClasses["HDD"])
	assert.Len(t, cfg.Provisioning.TierStorageClasses, 2)
}

// 일부 키만 정의해도 그 키만 덮어쓰고 나머지는 기본값을 유지해야 한다(부분 병합).
func TestLoad_PartialOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "provisioning:\n" +
		"  default_storage_class: storage-hdd\n" +
		"  tier_storage_classes:\n" +
		"    NVME: custom-fast\n"
	assert.NoError(t, os.WriteFile(p, []byte(yaml), 0o644))

	cfg, err := Load(p)
	assert.NoError(t, err)
	assert.Equal(t, "storage-hdd", cfg.Provisioning.DefaultStorageClass)        // overridden
	assert.Equal(t, "custom-fast", cfg.Provisioning.TierStorageClasses["NVME"]) // overridden
	assert.Equal(t, "storage-hdd", cfg.Provisioning.TierStorageClasses["HDD"])  // default kept
}

// 레거시 4티어 키(L1~S3)·모르는 키는 2티어 매핑을 덮어쓰지 않는다(새 PVC는 새 SC 이름, 2티어 계약 2단계).
func TestLoad_LegacyTierKeysIgnored(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "provisioning:\n" +
		"  tier_storage_classes:\n" +
		"    L1: storage-l1\n" +
		"    L2: storage-l2\n" +
		"    S3: storage-s3\n" +
		"    bogus: x\n"
	assert.NoError(t, os.WriteFile(p, []byte(yaml), 0o644))

	cfg, err := Load(p)
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"NVME": "storage-nvme", "HDD": "storage-hdd"}, cfg.Provisioning.TierStorageClasses)
}

// NormalizeTier는 2티어 계약의 레거시 정규화 목록을 따른다(대소문자 무시, 모르는 값은 "").
func TestNormalizeTier_TwoTierContract(t *testing.T) {
	for _, v := range []string{"NVME", "nvme", "L1", "l2", "storage-l1", "storage-l2", "burst", "cache", "performance", "storage-burst", "storage-cache", "storage-performance", "storage-nvme", "ssd", "fast", "ultra-fast"} {
		assert.Equal(t, TierNVME, NormalizeTier(v), v)
	}
	for _, v := range []string{"HDD", "hdd", "L3", "S3", "storage-l3", "storage-s3", "capacity", "archive", "storage-capacity", "storage-archive", "storage-hdd", "cold"} {
		assert.Equal(t, TierHDD, NormalizeTier(v), v)
	}
	for _, v := range []string{"", "bogus", "Tier1", "checkpoint-immediate", "standard"} { // standard는 흔한 기본 SC 이름(kind·local-path)이라 HDD로 읽지 않는다
		assert.Equal(t, "", NormalizeTier(v), v)
	}
}

// 소문자 tier 키도 대문자로 정규화돼 저장돼야 한다(normalizeTier 결과와 매칭).
func TestLoad_TierKeyNormalized(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "provisioning:\n" +
		"  tier_storage_classes:\n" +
		"    nvme: lower-fast\n"
	assert.NoError(t, os.WriteFile(p, []byte(yaml), 0o644))

	cfg, err := Load(p)
	assert.NoError(t, err)
	assert.Equal(t, "lower-fast", cfg.Provisioning.TierStorageClasses["NVME"])
}

// 다른 섹션(migration/metrics/logging)이 함께 있어도 무시되고 에러 없이 파싱돼야 한다.
func TestLoad_IgnoresUnknownSections(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "migration:\n" +
		"  default_timeout: 600\n" +
		"logging:\n" +
		"  level: info\n" +
		"provisioning:\n" +
		"  default_storage_class: storage-hdd\n"
	assert.NoError(t, os.WriteFile(p, []byte(yaml), 0o644))

	cfg, err := Load(p)
	assert.NoError(t, err)
	assert.Equal(t, "storage-hdd", cfg.Provisioning.DefaultStorageClass)
}

func TestResolvePath_EnvOverride(t *testing.T) {
	t.Setenv(envConfigPath, "/custom/path/config.yaml")
	assert.Equal(t, "/custom/path/config.yaml", ResolvePath())
}

func TestResolvePath_Default(t *testing.T) {
	t.Setenv(envConfigPath, "")
	assert.Equal(t, defaultConfigPath, ResolvePath())
}

// 레거시 default_storage_class(v2.9 ConfigMap 잔존)는 같은 티어의 2티어 SC로 바꾼다(새 PVC가 레거시 SC로 가지 않게).
func TestLoad_LegacyDefaultStorageClassMapped(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	assert.NoError(t, os.WriteFile(p, []byte("provisioning:\n  default_storage_class: storage-l3\n"), 0o644))
	cfg, err := Load(p)
	assert.NoError(t, err)
	assert.Equal(t, "storage-hdd", cfg.Provisioning.DefaultStorageClass)
	// 레거시가 아닌 기관 고유 SC 이름은 운영자 선택이므로 그대로 둔다.
	assert.NoError(t, os.WriteFile(p, []byte("provisioning:\n  default_storage_class: site-gold\n"), 0o644))
	cfg, err = Load(p)
	assert.NoError(t, err)
	assert.Equal(t, "site-gold", cfg.Provisioning.DefaultStorageClass)
}
