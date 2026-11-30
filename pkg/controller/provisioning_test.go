package controller

import (
	"testing"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/assert"
)

// config 미지정(nil) 시 빌트인 기본 매핑(NVME→storage-nvme, HDD→storage-hdd)으로 동작해야 한다.
// MockK8sClient 는 autoscaling_test.go 에 정의된 것을 재사용한다.
func TestTierToStorageClass_Defaults(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, nil)

	assert.Equal(t, "storage-nvme", pc.tierToStorageClass("NVME"))
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("HDD"))

	// 레거시 4티어·별칭은 2티어로 정규화된다(L1·L2→NVME, L3·S3→HDD).
	assert.Equal(t, "storage-nvme", pc.tierToStorageClass("L1"))
	assert.Equal(t, "storage-nvme", pc.tierToStorageClass("cache"))
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("S3"))
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("archive"))
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("storage-l3"))

	// 알 수 없는 tier 는 빈 문자열(HDD로 떨어뜨리지 않음).
	assert.Equal(t, "", pc.tierToStorageClass("bogus"))

	// 기본 fallback SC.
	assert.Equal(t, "storage-nvme", pc.defaultStorageClass)
}

// config 가 일부 tier 만 override 해도 나머지는 기본값이 유지돼야 한다(생성자 병합).
func TestTierToStorageClass_ConfigOverride(t *testing.T) {
	cfg := &config.ProvisioningConfig{
		DefaultStorageClass: "storage-hdd",
		TierStorageClasses: map[string]string{
			"NVME": "fast-nvme",
			"L3":   "legacy-ignored", // 레거시 키는 매핑을 덮어쓰지 않는다
		},
	}
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, cfg)

	assert.Equal(t, "fast-nvme", pc.tierToStorageClass("NVME"))  // overridden
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("HDD")) // default kept
	assert.Equal(t, "storage-hdd", pc.tierToStorageClass("L3"))  // legacy key ignored
	assert.Equal(t, "storage-hdd", pc.defaultStorageClass)       // configurable fallback
}

// 소문자 tier 키로 override 해도 정규화돼 매칭돼야 한다.
func TestTierToStorageClass_LowercaseKeyOverride(t *testing.T) {
	cfg := &config.ProvisioningConfig{
		TierStorageClasses: map[string]string{
			"nvme": "hot-tier",
		},
	}
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, cfg)

	assert.Equal(t, "hot-tier", pc.tierToStorageClass("NVME"))
	assert.Equal(t, "hot-tier", pc.tierToStorageClass("performance")) // legacy → NVME
}

// tierForStorageClass 는 SC 이름에서 tier 를 역추론한다(미매칭 시 판정 불가 "").
func TestTierForStorageClass(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, nil)

	assert.Equal(t, "NVME", pc.tierForStorageClass("storage-nvme"))
	assert.Equal(t, "HDD", pc.tierForStorageClass("storage-hdd"))
	assert.Equal(t, "", pc.tierForStorageClass("nonexistent-sc"))
}

// selectStorageClass·GetRecommendation 은 2티어만 내고, 모르는 워크로드 유형을 HDD/S3로 떨어뜨리지 않는다.
func TestTwoTierSelectionAndRecommendation(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, nil)

	assert.Equal(t, "NVME", pc.selectStorageClass(&types.ProvisioningRequest{WorkloadType: "training"}))
	assert.Equal(t, "HDD", pc.selectStorageClass(&types.ProvisioningRequest{WorkloadType: "inference"}))
	assert.Equal(t, "NVME", pc.selectStorageClass(&types.ProvisioningRequest{WorkloadType: "data-pipeline"}))
	assert.Equal(t, "NVME", pc.selectStorageClass(&types.ProvisioningRequest{RequiredReadThroughput: 700}))
	assert.Equal(t, "NVME", pc.selectStorageClass(&types.ProvisioningRequest{RequiredIOPS: 9000}))
	assert.Equal(t, "HDD", pc.selectStorageClass(&types.ProvisioningRequest{RequiredIOPS: 100}))
	// 모르는 유형 → 설정 기본 SC(default_storage_class)의 티어.
	assert.Equal(t, "NVME", pc.selectStorageClass(&types.ProvisioningRequest{WorkloadType: "mystery"}))
	cfgPC := NewProvisioningController(new(MockK8sClient), nil, nil, &config.ProvisioningConfig{DefaultStorageClass: "storage-hdd"})
	assert.Equal(t, "HDD", cfgPC.selectStorageClass(&types.ProvisioningRequest{WorkloadType: "mystery"}))

	assert.Equal(t, "NVME", pc.GetRecommendation("training").RecommendedClass)
	assert.Equal(t, "NVME", pc.GetRecommendation("training").RecommendedProfile.Name)
	assert.Equal(t, "HDD", pc.GetRecommendation("inference").RecommendedClass)
	assert.Equal(t, "NVME", pc.GetRecommendation("data-pipeline").RecommendedClass)
	unknown := pc.GetRecommendation("mystery")
	assert.Equal(t, "", unknown.RecommendedClass)
	assert.Contains(t, unknown.Reasoning, "판정 불가")
}

// validateRequest 는 2티어와 레거시 이름을 받아 NVME/HDD 로 정규화하고, 모르는 값은 거부한다.
func TestValidateRequest_TwoTier(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, nil)
	base := func(sc string) *types.ProvisioningRequest {
		return &types.ProvisioningRequest{WorkloadName: "w", WorkloadNamespace: "ns", WorkloadType: "training", StorageSize: "1Gi", StorageClass: sc}
	}
	for in, want := range map[string]string{"NVME": "NVME", "hdd": "HDD", "L2": "NVME", "S3": "HDD", "storage-l1": "NVME", "storage-hdd": "HDD"} {
		r := base(in)
		assert.NoError(t, pc.validateRequest(r), in)
		assert.Equal(t, want, r.StorageClass, in)
	}
	assert.Error(t, pc.validateRequest(base("bogus")))
}

// 레거시 default SC를 넘겨도 2티어 SC로 바뀌고, 레거시 SC 이름은 정규화로 tier를 역추론한다.
func TestProvisioning_LegacyDefaultAndTierFallback(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, &config.ProvisioningConfig{DefaultStorageClass: "storage-l2"})
	assert.Equal(t, "storage-nvme", pc.defaultStorageClass)
	assert.Equal(t, "NVME", pc.tierForStorageClass("storage-l1"))
	assert.Equal(t, "HDD", pc.tierForStorageClass("storage-s3"))
	assert.Equal(t, "", pc.tierForStorageClass("standard"))
}
