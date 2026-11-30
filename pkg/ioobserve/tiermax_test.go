package ioobserve

import (
	"encoding/json"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/gluesysredis"
)

func envFunc(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestTierMaxFromEnvEmptyByDefault(t *testing.T) {
	cfg := TierMaxFromEnv(envFunc(nil))
	if !cfg.Empty() {
		t.Fatalf("기본값은 설정 없음이어야 한다: %+v", cfg)
	}
}

func TestTierMaxFromEnvParsesTiers(t *testing.T) {
	cfg := TierMaxFromEnv(envFunc(map[string]string{
		"KETI_TIER_MAX_IOPS_NVME":       "250000",
		"KETI_TIER_MAX_THROUGHPUT_NVME": "6500000000",
		"KETI_TIER_MAX_THROUGHPUT_HDD":  "1200000000",
		"KETI_TIER_NAME":                "HDD",
	}))
	if cfg.Empty() {
		t.Fatal("설정을 못 읽었다")
	}
	nvme := cfg.Values["NVME"]
	if nvme.IOPS == nil || *nvme.IOPS != 250000 || nvme.ThroughputBPS == nil || *nvme.ThroughputBPS != 6500000000 {
		t.Fatalf("NVME = %+v", nvme)
	}
	hdd := cfg.Values["HDD"]
	if hdd.IOPS != nil {
		t.Fatalf("HDD iops 설정이 없는데 값이 있다: %+v", hdd)
	}
	if hdd.ThroughputBPS == nil || *hdd.ThroughputBPS != 1200000000 {
		t.Fatalf("HDD = %+v", hdd)
	}
	if cfg.SelfTier != "HDD" {
		t.Fatalf("SelfTier = %q", cfg.SelfTier)
	}
	// 값이 이상하면(0·음수·문자) 설정 없음으로 둔다 — 지어내지 않는다.
	bad := TierMaxFromEnv(envFunc(map[string]string{
		"KETI_TIER_MAX_IOPS_NVME": "0", "KETI_TIER_MAX_THROUGHPUT_NVME": "abc",
		"KETI_TIER_MAX_IOPS_HDD": "-5",
	}))
	if !bad.Empty() {
		t.Fatalf("잘못된 값을 받아들였다: %+v", bad)
	}
	// GLUESYS_TIERS 의 티어 이름도 찾아본다(대문자 정규화).
	g := TierMaxFromEnv(envFunc(map[string]string{"GLUESYS_TIERS": "NVMe,HDD", "KETI_TIER_MAX_IOPS_NVME": "1000"}))
	if v := g.Values["NVME"]; v.IOPS == nil || *v.IOPS != 1000 {
		t.Fatalf("GLUESYS_TIERS 경로 = %+v", g.Values)
	}
}

// 설정이 없으면 출력이 한 바이트도 달라지지 않는다.
func TestTierMaxEmptyIsByteIdentical(t *testing.T) {
	before, err := json.Marshal(snapOff(t))
	if err != nil {
		t.Fatal(err)
	}
	s := snapOff(t)
	applyTierMax(s, TierMaxConfig{}, "HDD")
	after, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("설정이 없는데 출력이 달라졌다\n%s\n%s", before, after)
	}
}

func tierMaxCfg() TierMaxConfig {
	iops, bps := 250000.0, 6500000000.0
	hddBps := 1200000000.0
	return TierMaxConfig{Values: map[string]TierMaxValues{
		"NVME": {IOPS: &iops, ThroughputBPS: &bps},
		"HDD":  {ThroughputBPS: &hddBps},
	}}
}

// 글루시스 메타의 티어로 설정값을 고른다.
func TestTierMaxUsesGluesysTier(t *testing.T) {
	g := reading() // storage_tier = HDD
	opt := baseOpt()
	opt.Gluesys = g
	opt.TierMax = tierMaxCfg()
	s := assembleWith(t, opt)
	tp := s.Metrics.MaxThroughputBytesPerSec
	if tp == nil || tp.Value == nil || *tp.Value != 1200000000 {
		t.Fatalf("max_throughput = %+v (HDD 설정값이어야 한다)", tp)
	}
	if tp.Availability != "available" || tp.Quality != "measured" || tp.Scope != "node" {
		t.Fatalf("표기가 다르다: %+v", tp)
	}
	if !strings.Contains(tp.Source, "KETI_TIER_MAX_") {
		t.Fatalf("출처에 설정 표시가 없다: %q", tp.Source)
	}
	if !strings.Contains(tp.Reason, "HDD") || !strings.Contains(tp.Reason, "워크로드 실측이 아님") {
		t.Fatalf("사유가 다르다: %q", tp.Reason)
	}
	// HDD 는 iops 설정이 없으므로 그대로 unavailable 이다(지어내지 않는다).
	if s.Metrics.MaxIOPS.Availability != "unavailable" {
		t.Fatalf("설정 없는 max_iops 가 채워졌다: %+v", s.Metrics.MaxIOPS)
	}
	// node_metrics 쪽도 같은 값으로 맞춘다.
	nm := s.NodeMetrics.Metrics["max_throughput_bytes_per_sec"]
	if nm.Value == nil || *nm.Value != 1200000000 {
		t.Fatalf("node_metrics = %+v", nm)
	}
}

// 글루시스가 없으면 KETI_TIER_NAME 을 쓴다.
func TestTierMaxUsesSelfTierWhenNoGluesys(t *testing.T) {
	cfg := tierMaxCfg()
	cfg.SelfTier = "nvme" // 대소문자 무관
	opt := baseOpt()
	opt.TierMax = cfg
	s := assembleWith(t, opt)
	if s.Metrics.MaxIOPS.Value == nil || *s.Metrics.MaxIOPS.Value != 250000 {
		t.Fatalf("max_iops = %+v", s.Metrics.MaxIOPS)
	}
	if !strings.Contains(s.Metrics.MaxIOPS.Reason, "KETI_TIER_NAME") {
		t.Fatalf("티어 출처 설명이 없다: %q", s.Metrics.MaxIOPS.Reason)
	}
}

// 티어를 알 수 없으면 값을 넣지 않고 사유만 남긴다.
func TestTierMaxUnknownTierLeavesUnavailable(t *testing.T) {
	opt := baseOpt()
	opt.TierMax = tierMaxCfg() // SelfTier 없음, 글루시스 없음
	s := assembleWith(t, opt)
	if s.Metrics.MaxIOPS.Availability != "unavailable" || s.Metrics.MaxIOPS.Value != nil {
		t.Fatalf("값이 들어갔다: %+v", s.Metrics.MaxIOPS)
	}
	if !strings.Contains(s.Metrics.MaxIOPS.Reason, "티어를 알 수 없어") {
		t.Fatalf("사유가 없다: %q", s.Metrics.MaxIOPS.Reason)
	}
}

// 설정에 없는 티어면 사유만 남긴다.
func TestTierMaxMissingTierConfig(t *testing.T) {
	g := reading()
	g.StorageTier = gluesysredis.TextField{Value: "S3", OK: true}
	opt := baseOpt()
	opt.Gluesys = g
	opt.TierMax = tierMaxCfg()
	s := assembleWith(t, opt)
	if s.Metrics.MaxIOPS.Availability != "unavailable" {
		t.Fatalf("값이 들어갔다: %+v", s.Metrics.MaxIOPS)
	}
	if !strings.Contains(s.Metrics.MaxIOPS.Reason, "S3") {
		t.Fatalf("사유에 티어가 없다: %q", s.Metrics.MaxIOPS.Reason)
	}
}
