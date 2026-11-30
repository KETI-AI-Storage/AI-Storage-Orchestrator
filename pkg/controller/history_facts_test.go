// Package controller 는 마이그레이션 이력이 실행 조건과 판단 근거, 롤백 여부를 남기는지 확인한다.
//
// Author: 미정 <미정@keti.re.kr>
// Created: 2026-11-02
package controller

import (
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// TestHistoryFactsRecordsConditionBasisAndRollback 은 이력 세 필드가 요청과 결과에서 채워지는지 본다.
func TestHistoryFactsRecordsConditionBasisAndRollback(t *testing.T) {
	job := &MigrationJob{Request: &types.MigrationRequest{
		WorkloadType: "Pod", TargetNode: "n1", PolicyName: "p",
	}}
	cond, basis, rolled := historyFacts(job, "success", "", false)
	if cond != "policy=p; workload_type=Pod" || basis != "completed on n1" || rolled == nil || *rolled {
		t.Fatalf("success facts = %s | %s | %v", cond, basis, rolled)
	}
	_, basis, rolled = historyFacts(job, "fail", "timeout", true)
	if basis != "timeout" || rolled == nil || !*rolled {
		t.Fatalf("fail facts = %s | %v", basis, rolled)
	}
	job.Request.Stage = ""
	job.Request.PolicyName = ""
	job.Request.WorkloadType = ""
	cond, _, _ = historyFacts(job, "success", "", false)
	if cond != "direct api request" {
		t.Fatalf("empty request condition = %s", cond)
	}
}
