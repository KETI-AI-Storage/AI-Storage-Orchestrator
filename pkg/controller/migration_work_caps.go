package controller

// v2.13 bundle 3 item 5: 공통 보호 — 이동 작업의 CPU·대역폭 상한(migration 쪽 기록).
//
// migration 이 만드는 파드는 단계 파드(decode/filter/output)와 이동된 Kueue Job 뿐이고, 둘 다 원본 파드의 사용자
// 컨테이너를 옮긴 것이다(보조 컨테이너가 아니다). 체크포인트 데이터는 워크로드가 직접 체크포인트 PVC 에 쓰며
// 오케스트레이터의 복사 단계는 없다. 그래서 상한을 걸 보조 컨테이너가 없다:
//   - CPU·메모리: 사용자 컨테이너 자원은 바꾸지 않는다 → applied_to 비어 있음 + 사유.
//   - 대역폭: 복사 도구가 없으니 tool=unavailable, CNI 애노테이션을 단계 파드에 달면 output 단계 파드(=이동된 워크로드)에
//     계속 남아 워크로드 네트워크를 제한하므로 달지 않는다 → cni_annotation=unavailable.
// 기존 보호는 그대로다: 단계 경계(단계마다 완료 확인 뒤 다음 단계)·체크포인트 PVC, 선점 체크포인트 grace,
// 서비스형(Deployment/ReplicaSet/StatefulSet 소유) 파드는 migration 이 아예 옮기지 않는다(ControllerManagedPodUnsupported 거부
// → 가용 복제본이 줄지 않는다).

import (
	"log"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"
)

const (
	migrationNoHelperNote = "migration creates no orchestrator copy helper: stage pods (decode/filter/output) and the moved Kueue Job run the " +
		"user's own containers (their resources are kept); checkpoint data is written by the workload to the checkpoint claim"
	migrationNoCopyTool = "unavailable(no orchestrator copy step in migration; checkpoint data is written by the workload itself)"
	migrationNoCNI      = "unavailable(only user workload pods are created; a bandwidth annotation would stay on the moved workload " +
		"after the output stage, so it is not set)"
)

// SetWorkCaps 는 이동 작업 상한 설정을 연결한다.
func (mc *MigrationController) SetWorkCaps(c k8s.WorkCaps) {
	mc.migrationsMux.Lock()
	mc.workCaps = c
	mc.migrationsMux.Unlock()
}

// migrationWorkCapsRecord 는 migration 의 상한 기록이다(꺼져 있으면 nil).
func migrationWorkCapsRecord(c k8s.WorkCaps) *types.WorkCapsRecord {
	rec := c.Record()
	if rec == nil {
		return nil
	}
	rec.Notes = append(rec.Notes, migrationNoHelperNote)
	if c.BandwidthMbps > 0 {
		rec.BandwidthLayers[k8s.BandwidthLayerTool] = migrationNoCopyTool
		rec.BandwidthLayers[k8s.BandwidthLayerCNI] = migrationNoCNI
	} else {
		rec.BandwidthLayers[k8s.BandwidthLayerTool] = "unavailable(no bandwidth limit configured)"
		rec.BandwidthLayers[k8s.BandwidthLayerCNI] = "unavailable(no bandwidth limit configured)"
	}
	return rec
}

// recordMigrationWorkCaps 는 켜져 있을 때 MigrationDetails.WorkCaps 를 채우고 [CAPS] 줄을 남긴다.
func (mc *MigrationController) recordMigrationWorkCaps(job *MigrationJob) {
	mc.migrationsMux.Lock()
	rec := migrationWorkCapsRecord(mc.workCaps)
	if rec == nil || job == nil || job.Details == nil || job.Details.WorkCaps != nil {
		mc.migrationsMux.Unlock()
		return
	}
	job.Details.WorkCaps = rec
	mc.migrationsMux.Unlock()
	log.Print(k8s.CapsLogLine("migration", job.ID, "", rec))
}
