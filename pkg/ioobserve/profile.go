package ioobserve

import (
	"sort"
	"strings"
)

// 환경 프로필: 환경에 따라 달라지는 "측정 불가" 사유는 코드에 고정하지 않고 env로 주입한다(설치 환경별 차트 values).
// 미설정이면 무엇이 없는지(설정되지 않았는지)만 말하는 일반 사유를 쓴다 — 특정 환경(예: 단일 디스크)을 단정하지 않는다.
const (
	EnvReasonCalibration = "IO_OBSERVER_REASON_CALIBRATION" // max_iops·max_throughput 미측정 사유
	EnvReasonTopology    = "IO_OBSERVER_REASON_TOPOLOGY"    // storage_node_id·rack_id 미측정 사유

	DefaultCalibrationReason = "티어 최대 성능 기준값(캘리브레이션 결과) 미설정"
	DefaultTopologyReason    = "스토리지 노드·랙 토폴로지 제공원 미설정"

	// ReasonNFSExportStatvfs: NFS 마운트의 statvfs는 볼륨 할당량이 아니라 export 파일시스템 전체를 반환한다(프로토콜 성질).
	ReasonNFSExportStatvfs = "NFS statvfs는 export 파일시스템 전체 용량을 반환(볼륨별 용량 아님)"
)

// EnvProfile은 환경별 사유 문구다.
type EnvProfile struct {
	CalibrationReason string
	TopologyReason    string
}

// ProfileFromEnv는 getenv(os.Getenv 등)로 프로필을 읽는다.
func ProfileFromEnv(getenv func(string) string) EnvProfile {
	return EnvProfile{CalibrationReason: strings.TrimSpace(getenv(EnvReasonCalibration)), TopologyReason: strings.TrimSpace(getenv(EnvReasonTopology))}
}

func (p EnvProfile) calibration() string {
	return firstNonEmpty(p.CalibrationReason, DefaultCalibrationReason)
}
func (p EnvProfile) topology() string { return firstNonEmpty(p.TopologyReason, DefaultTopologyReason) }

// lustreReason은 볼륨 파일시스템 유형으로 Lustre 식별자(jobid·FID)가 없는 이유를 말한다.
func lustreReason(fstypes []string) string {
	seen := map[string]bool{}
	var list []string
	for _, f := range fstypes {
		if f == "lustre" {
			return "Lustre 볼륨이나 jobstats·FID 조회 미구현(Lustre provider 연동 필요)"
		}
		if f != "" && !seen[f] {
			seen[f] = true
			list = append(list, f)
		}
	}
	sort.Strings(list)
	if len(list) == 0 {
		return "볼륨 파일시스템 유형 미관측으로 Lustre jobstats·FID 판단 불가"
	}
	return "볼륨이 Lustre가 아님(fstype=" + strings.Join(list, ",") + ")으로 jobstats·changelog·FID 해당 없음"
}
