// Package operatorfacade의 match_nodes는 closed loop [P3] Match 후보 노드의 tier·자원 실측을 수집한다.
//
// 이전에는 후보에 노드 이름만 실려 tier_fit·headroom·move_cost가 항상 degraded(50)였고, 점수가 weight
// profile과 무관하게 congestion 하나로만 정해졌다. 이 파일은 K8s Node/Pod에서 실측을 읽어 후보에 싣는다.
//
// Author: 미정 <미정>
// Created: 2026-10-07
package operatorfacade

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/matching"
)

// MatchNodeSource는 [P3] 후보 노드의 tier(라벨)와 자원(allocatable·requested) 실측을 제공한다.
type MatchNodeSource interface {
	MatchNodes(ctx context.Context, names []string) ([]matching.NodeCapability, []matching.NodeResource, error)
}

// KubeMatchNodeSource는 K8s API에서 Node 라벨·allocatable과 그 노드의 종료되지 않은 Pod 요청량을 읽는다.
type KubeMatchNodeSource struct {
	Client kubernetes.Interface
}

// MatchNodes는 names 순서대로 후보 tier와 자원을 반환한다. 한 노드라도 읽지 못하면 error다(부분 날조 없음).
func (k KubeMatchNodeSource) MatchNodes(ctx context.Context, names []string) ([]matching.NodeCapability, []matching.NodeResource, error) {
	if k.Client == nil {
		return nil, nil, fmt.Errorf("kubernetes client is not configured")
	}
	caps := make([]matching.NodeCapability, 0, len(names))
	res := make([]matching.NodeResource, 0, len(names))
	for _, name := range names {
		node, err := k.Client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, nil, fmt.Errorf("get node %s: %w", name, err)
		}
		pods, err := k.Client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
		if err != nil {
			return nil, nil, fmt.Errorf("list pods on node %s: %w", name, err)
		}
		var reqCPU, reqMem resource.Quantity
		for i := range pods.Items {
			pod := &pods.Items[i]
			// 다른 노드 파드는 제외(fieldSelector 미지원 클라이언트 대비), 종료된 파드는 자원을 점유하지 않는다.
			if pod.Spec.NodeName != name || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			cpu, mem := podEffectiveRequests(pod)
			reqCPU.Add(cpu)
			reqMem.Add(mem)
		}
		alloc := node.Status.Allocatable
		caps = append(caps, matching.NodeCapability{Node: name, Tiers: nodeStorageTiers(node.Labels)})
		res = append(res, matching.NodeResource{
			Node:             name,
			AllocatableCPU:   float64(alloc.Cpu().MilliValue()) / 1000,
			RequestedCPU:     float64(reqCPU.MilliValue()) / 1000,
			AllocatableMemMi: float64(alloc.Memory().Value()) / (1024 * 1024),
			RequestedMemMi:   float64(reqMem.Value()) / (1024 * 1024),
		})
	}
	return caps, res, nil
}

// podEffectiveRequests는 스케줄러와 같이 max(컨테이너 요청 합, 가장 큰 init 컨테이너 요청)를 반환한다.
func podEffectiveRequests(pod *corev1.Pod) (resource.Quantity, resource.Quantity) {
	var cpu, mem resource.Quantity
	for _, c := range pod.Spec.Containers {
		cpu.Add(c.Resources.Requests[corev1.ResourceCPU])
		mem.Add(c.Resources.Requests[corev1.ResourceMemory])
	}
	for _, c := range pod.Spec.InitContainers {
		if q := c.Resources.Requests[corev1.ResourceCPU]; q.Cmp(cpu) > 0 {
			cpu = q.DeepCopy()
		}
		if q := c.Resources.Requests[corev1.ResourceMemory]; q.Cmp(mem) > 0 {
			mem = q.DeepCopy()
		}
	}
	return cpu, mem
}

// nodeStorageTiers는 스케줄러 StorageTierAware.getNodeStorageTiers와 같은 라벨 규칙으로 노드 tier를 읽는다.
// v2.10 2티어 계약에 따라 결과는 정규 값 NVME/HDD 다(레거시 L1·L2 라벨→NVME, L3·S3 라벨→HDD).
// 라벨이 없으면 nil(→ tier_fit 은 "node provides no known tier" 로 정직하게 0점).
func nodeStorageTiers(labels map[string]string) []string {
	var tiers []string
	add := func(t string) {
		if t == "" {
			return
		}
		for _, e := range tiers {
			if e == t {
				return
			}
		}
		tiers = append(tiers, t)
	}
	if labels["storage.keti.io/tier.l1"] == "true" || labels["storage.keti.io/tier.cache-burst"] == "true" {
		add(config.TierNVME)
	}
	if labels["storage.keti.io/tier.l2"] == "true" || labels["storage.keti.io/tier.nvme-hot"] == "true" {
		add(config.TierNVME)
	}
	if labels["storage.keti.io/tier.l3"] == "true" || labels["storage.keti.io/tier.hdd-capacity"] == "true" {
		add(config.TierHDD)
	}
	if labels["storage.keti.io/tier.s3"] == "true" || labels["storage.keti.io/tier.object-archive"] == "true" {
		add(config.TierHDD)
	}
	if raw, ok := labels["storage.keti.io/tier"]; ok {
		add(parseStorageTier(raw))
	}
	for key, t := range map[string]string{"storage-tier/memory": config.TierNVME, "storage-tier/nvme": config.TierNVME, "storage-tier/ssd": config.TierNVME, "storage-tier/hdd": config.TierHDD, "storage-tier/archive": config.TierHDD} {
		if _, ok := labels[key]; ok {
			add(t)
		}
	}
	if raw, ok := labels["storage-tier"]; ok {
		add(parseStorageTier(raw))
	}
	return tiers
}

// parseStorageTier는 노드 라벨 값의 tier 를 NVME/HDD 로 읽는다. 2티어 계약 정규화 목록을 먼저 쓰고,
// 스케줄러 parseStorageTier와 같은 노드 라벨 별칭(memory/hot/warm/object/...)을 그 다음에 쓴다. 모르는 값은 "".
func parseStorageTier(raw string) string {
	if t := config.NormalizeTier(raw); t != "" {
		return t
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "burst-buffer", "ultra-low-latency", "memory", "ram", "hot", "hot-data", "low-latency", "csd", "computational":
		return config.TierNVME
	case "warm", "warm-cold", "object", "object-storage", "archiving", "cloud", "cloud-storage":
		return config.TierHDD
	}
	return ""
}
