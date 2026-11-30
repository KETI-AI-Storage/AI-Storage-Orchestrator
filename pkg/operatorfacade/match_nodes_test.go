// Package operatorfacade는 closed loop [P3] Match 후보에 노드 tier·자원 실측이 실리는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-07
package operatorfacade

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"ai-storage-orchestrator/pkg/matching"
	"ai-storage-orchestrator/pkg/types"
)

func testNode(name string, labels map[string]string, cpu, mem string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem),
		}},
	}
}

func testPod(name, node string, phase corev1.PodPhase, cpu, mem string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)},
		}}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// 노드 tier 는 스케줄러 StorageTierAware.getNodeStorageTiers 와 같은 라벨 규칙으로 읽는다.
func TestNodeStorageTiersFollowSchedulerLabelRules(t *testing.T) {
	cases := []struct {
		labels map[string]string
		want   []string
	}{
		// 2티어 계약: 레거시 L1·L2 라벨은 NVME, L3·S3 라벨은 HDD 로 읽는다(중복 제거).
		{map[string]string{"storage.keti.io/tier.l1": "true", "storage.keti.io/tier.nvme-hot": "true"}, []string{"NVME"}},
		{map[string]string{"storage.keti.io/tier": "L3"}, []string{"HDD"}},
		{map[string]string{"storage-tier/hdd": "", "storage-tier/archive": ""}, []string{"HDD"}},
		{map[string]string{"storage-tier": "l2"}, []string{"NVME"}},
		{map[string]string{"storage.keti.io/tier": "NVME", "storage-tier": "storage-hdd"}, []string{"HDD", "NVME"}},
		{map[string]string{"storage.keti.io/tier": "quantum"}, nil}, // 모르는 값은 HDD 로 떨어뜨리지 않음
		{map[string]string{"kubernetes.io/hostname": "x"}, nil},
	}
	for _, c := range cases {
		got := nodeStorageTiers(c.labels)
		sort.Strings(got)
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("nodeStorageTiers(%v) = %v, want %v", c.labels, got, c.want)
		}
	}
}

// allocatable 과, 그 노드의 종료되지 않은 파드 요청량 합을 실측으로 읽는다(Succeeded/Failed·다른 노드 제외).
func TestKubeMatchNodeSourceReadsTiersAndResources(t *testing.T) {
	client := k8sfake.NewSimpleClientset(
		testNode("n1", map[string]string{"storage.keti.io/tier": "NVME"}, "8", "32Gi"),
		testPod("run", "n1", corev1.PodRunning, "2", "4Gi"),
		testPod("pend", "n1", corev1.PodPending, "500m", "1Gi"),
		testPod("done", "n1", corev1.PodSucceeded, "4", "8Gi"),
		testPod("other", "n2", corev1.PodRunning, "4", "8Gi"),
	)
	caps, res, err := KubeMatchNodeSource{Client: client}.MatchNodes(context.Background(), []string{"n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0].Node != "n1" || !reflect.DeepEqual(caps[0].Tiers, []string{"NVME"}) {
		t.Fatalf("caps = %+v", caps)
	}
	want := matching.NodeResource{Node: "n1", AllocatableCPU: 8, RequestedCPU: 2.5, AllocatableMemMi: 32768, RequestedMemMi: 5120}
	if len(res) != 1 || res[0] != want {
		t.Fatalf("resources = %+v, want %+v", res, want)
	}
}

type stubNodeSource struct {
	caps []matching.NodeCapability
	res  []matching.NodeResource
	err  error
}

func (s stubNodeSource) MatchNodes(context.Context, []string) ([]matching.NodeCapability, []matching.NodeResource, error) {
	return s.caps, s.res, s.err
}

// [P3] 입력: 노드 소스가 있으면 후보에 tier·자원이 실리고 required_tier 가 전달된다 → tier_fit·headroom 이 실측(available).
func TestMatchInputCarriesNodeTiersAndResources(t *testing.T) {
	plan := &types.ActionPlanV1{Target: types.ActionTarget{NodeName: "n1"}, Parameters: map[string]interface{}{"source_node": "n0", "required_tier": "NVME"}}
	loop := MigrationClosedLoop{Nodes: stubNodeSource{
		caps: []matching.NodeCapability{{Node: "n1", Tiers: []string{"NVME"}}},
		res:  []matching.NodeResource{{Node: "n1", AllocatableCPU: 8, RequestedCPU: 1, AllocatableMemMi: 32768, RequestedMemMi: 4096}},
	}}
	in := loop.matchInput(context.Background(), plan, &types.StorageSnapshotV1{}, &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c"})
	if in.RequiredTier != "NVME" || len(in.Nodes) != 1 || !reflect.DeepEqual(in.Nodes[0].Tiers, []string{"NVME"}) || len(in.NodeResources) != 1 {
		t.Fatalf("input = %+v", in)
	}
	r := matching.Engine{Weights: migrationPolicyWeights}.Score(in)
	c := r.Candidates[0].Components
	if c.TierFit.Availability != "available" || c.Headroom.Availability != "available" {
		t.Fatalf("tier_fit=%s headroom=%s, want both available", c.TierFit.Availability, c.Headroom.Availability)
	}
}

// 노드 소스 실패 시 후보 이름만으로 진행(기존 degraded 동작)하고 Match 는 계속된다.
func TestMatchInputFallsBackToNamesWhenNodeSourceFails(t *testing.T) {
	plan := &types.ActionPlanV1{Target: types.ActionTarget{NodeName: "n1"}, Parameters: map[string]interface{}{"source_node": "n0"}}
	loop := MigrationClosedLoop{Nodes: stubNodeSource{err: errors.New("api down")}}
	in := loop.matchInput(context.Background(), plan, nil, &types.ContextEnvelopeV1{})
	if len(in.Nodes) != 1 || in.Nodes[0].Node != "n1" || len(in.NodeResources) != 0 {
		t.Fatalf("fallback input = %+v", in)
	}
}
