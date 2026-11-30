package controller

// v2.13 bundle 1: 선점 "회수 전 체크포인트 저장 시간 제공 → 저장 후 회수 → 저장 지점에서 재개",
// "서비스형은 최소 가용 복제본 범위 내".
//
//   - 체크포인트 시간(PREEMPTION_CHECKPOINT_GRACE_ENABLED=true): 퇴거(Eviction API)의 grace 를
//     PREEMPTION_CHECKPOINT_GRACE_SECONDS(기본 30)로 준다. kubelet 은 SIGTERM 을 보내고 그 시간만큼 기다린 뒤 종료한다.
//     플랫폼은 별도 체크포인트 신호를 보내지 않는다 — SIGTERM 에 저장하는지는 워크로드에 달렸다
//     (번들 training 이미지는 epoch 마다 체크포인트를 저장한다).
//   - 재개: controller 소유 파드(Job/ReplicaSet/StatefulSet/...)는 controller 가 다시 만든다 → resume=controller(<kind>/<name>)
//     (저장 지점 재개는 워크로드가 지원할 때). bare 파드는 플랫폼이 다시 만들지 않는다 → resume=not_possible(bare pod).
//   - 서비스형(ReplicaSet=Deployment, StatefulSet) 파드는 그 파드를 고르는 PDB 가 있을 때만 PDB 의 허용 중단 수
//     (status.disruptionsAllowed) 안에서 퇴거하고, 넘으면 사유와 함께 건너뛴다. PDB 가 없으면 최소값을 지어내지 않는다.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"ai-storage-orchestrator/pkg/types"
)

const (
	PreemptionCheckpointGraceSwitch  = "PREEMPTION_CHECKPOINT_GRACE_ENABLED"
	PreemptionCheckpointGraceSeconds = "PREEMPTION_CHECKPOINT_GRACE_SECONDS"
	defaultCheckpointGraceSeconds    = 30
)

// PreemptionCheckpointGrace 는 회수 전 체크포인트 저장 시간 설정이다(기본 꺼짐, 30초).
type PreemptionCheckpointGrace struct {
	Enabled bool
	Seconds int64
}

// LoadPreemptionCheckpointGrace 는 env 를 읽는다. 초가 비었거나 양수가 아니면 문서화된 기본값 30 이다.
func LoadPreemptionCheckpointGrace(getenv func(string) string) PreemptionCheckpointGrace {
	g := PreemptionCheckpointGrace{
		Enabled: strings.EqualFold(strings.TrimSpace(getenv(PreemptionCheckpointGraceSwitch)), "true"),
		Seconds: defaultCheckpointGraceSeconds,
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(getenv(PreemptionCheckpointGraceSeconds)), 10, 64); err == nil && v > 0 {
		g.Seconds = v
	}
	return g
}

// SetCheckpointGrace 는 회수 전 체크포인트 저장 시간 설정을 연결한다.
func (pc *PreemptionController) SetCheckpointGrace(g PreemptionCheckpointGrace) {
	if g.Seconds <= 0 {
		g.Seconds = defaultCheckpointGraceSeconds
	}
	pc.jobsMux.Lock()
	pc.checkpointGrace = g
	pc.jobsMux.Unlock()
}

func checkpointGraceNote(seconds int64) string {
	return fmt.Sprintf("victims get SIGTERM and %ds to save a checkpoint before they are killed; saving on SIGTERM depends on the workload "+
		"(the bundled training image saves a checkpoint per epoch); no other checkpoint signal is sent", seconds)
}

// resumePath 는 퇴거한 파드가 어떻게 재개되는지다(아무것도 다시 만들지 않는다 — 기록만).
func resumePath(ownerKind, ownerName string) string {
	if strings.TrimSpace(ownerKind) == "" {
		return "not_possible(bare pod)"
	}
	if strings.TrimSpace(ownerName) == "" {
		return fmt.Sprintf("controller(%s)", ownerKind)
	}
	return fmt.Sprintf("controller(%s/%s)", ownerKind, ownerName)
}

// resumeText 는 [P6] preemption 줄의 resume 필드다(퇴거 성공 파드만): ns/a:controller(Job/x),ns/b:not_possible(bare pod)
func resumeText(pods []types.PreemptedPodInfo) string {
	var out []string
	for _, p := range pods {
		if p.Status == "success" && p.Resume != "" {
			out = append(out, p.PodNamespace+"/"+p.PodName+":"+p.Resume)
		}
	}
	return strings.Join(out, ",")
}

// DisruptionBudgetReader 는 파드를 고르는 PodDisruptionBudget 과 지금 허용 중단 수(status.disruptionsAllowed)다
// (pkg/k8s.Client). 고르는 PDB 가 없으면 found=false.
type DisruptionBudgetReader interface {
	DisruptionBudgetFor(ctx context.Context, namespace, pod string) (name string, allowed int32, found bool, err error)
}

// pdbBudget 은 한 선점 작업 안에서 PDB 별로 이미 쓴 중단 수다.
type pdbBudget map[string]int32

func (b pdbBudget) used(name string) {
	if name != "" {
		b[name]++
	}
}

// serviceOwner 는 서비스형(Deployment 의 ReplicaSet, StatefulSet) 소유인지다.
func serviceOwner(kind string) bool {
	switch kind {
	case "ReplicaSet", "StatefulSet", "Deployment":
		return true
	}
	return false
}

// pdbAllows 는 서비스형 파드를 퇴거해도 PDB 범위 안인지다. 막히면 사유를 돌려준다. PDB 를 읽을 수 없으면 막지 않는다
// (Eviction API 가 서버에서 PDB 를 다시 확인한다).
func (pc *PreemptionController) pdbAllows(ctx context.Context, b *pdbBudget, pod types.PreemptionCandidate) (string, string) {
	if !serviceOwner(pod.OwnerKind) {
		return "", ""
	}
	r, ok := pc.k8sClient.(DisruptionBudgetReader)
	if !ok {
		return "", ""
	}
	name, allowed, found, err := r.DisruptionBudgetFor(ctx, pod.PodNamespace, pod.PodName)
	if err != nil || !found {
		return "", ""
	}
	key := pod.PodNamespace + "/" + name
	if allowed-(*b)[key] <= 0 {
		return "", fmt.Sprintf("PodDisruptionBudget %s allows %d more disruption(s) and %d already used by this preemption; "+
			"evicting %s/%s (%s/%s) would drop available replicas below the budget", key, allowed, (*b)[key], pod.PodNamespace, pod.PodName, pod.OwnerKind, pod.OwnerName)
	}
	return key, ""
}
