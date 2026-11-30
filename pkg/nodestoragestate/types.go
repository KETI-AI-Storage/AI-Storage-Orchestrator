// Package nodestoragestate는 v2.13 bundle 3 item 8 "노드 로컬 스토리지 상태 조회 API → CR → 스케줄러 캐시"의
// orchestrator 쪽(writer)이다.
//
// NODE_STORAGE_STATE_ENABLED=true 일 때만(기본 끔) 노드마다 스토리지 백엔드 어댑터(pkg/storagebackend,
// STORAGE_BACKEND_ADAPTER)의 QueryNodeStorage 를 부르고 결과를 NodeStorageState CR(cluster-scoped, 이름=노드)
// status 에 server-side apply 로 쓴다. 꺼져 있으면 노드 조회·CR 쓰기를 하지 않는다.
//
// lustre 는 lfs 출력(또는 그 파일)의 풀 용량만 실측으로 쓴다. gluesys-api 는 토큰 파일이 있을 때만 GET 한다.
// push 는 이 루프가 CR 을 쓰지 않는다. stub 은 source=stub·quality=missing,
// none/mantafs/flexa 는 source=none·quality=missing 과 사유를 쓴다. 없는 값은 지어내지 않는다.
// gluesys-mock(KETI 가정 API 모의 서버, 개발·nightly 전용)은 provider=mock·source=mock·quality=mock 을 쓴다(실측 아님;
// 스케줄러는 개발 스위치 SCHEDULER_ALLOW_MOCK_STORAGE=true 일 때만 사용).
//
// CRD: deployments/crd/nodestoragestates.apollo.keti.re.kr.yaml(스케줄러 config/crd/ 사본·키트 manifests/crds/ 와 바이트 동일).
// 스케줄러 쪽 Go 타입 사본(internal/nodestoragestate)과 필드 이름이 같아야 한다(양쪽 crd_test.go).
//
// Author: KETI <keti@keti.re.kr>
// Created: 2026-10-27
package nodestoragestate

import (
	"ai-storage-orchestrator/pkg/storagebackend"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// CRD 식별자.
const (
	Group      = "apollo.keti.re.kr"
	Version    = "v1alpha1"
	Kind       = "NodeStorageState"
	Resource   = "nodestoragestates"
	APIVersion = Group + "/" + Version
)

// GVR은 dynamic client 용 리소스다.
var GVR = schema.GroupVersionResource{Group: Group, Version: Version, Resource: Resource}

// NodeStorageState는 노드 하나의 로컬 스토리지 상태 CR 이다.
type NodeStorageState struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeStorageStateSpec   `json:"spec"`
	Status            NodeStorageStateStatus `json:"status,omitempty"`
}

// NodeStorageStateSpec은 대상 노드다.
type NodeStorageStateSpec struct {
	NodeName string `json:"nodeName"`
}

// NodeStorageStateStatus는 어댑터 답(값마다 품질)이다. 티어·품질 타입은 storagebackend 것을 그대로 쓴다.
type NodeStorageStateStatus struct {
	Provider      string                       `json:"provider,omitempty"`
	Source        string                       `json:"source,omitempty"`
	ObservedAt    *metav1.Time                 `json:"observedAt,omitempty"`
	Reason        string                       `json:"reason,omitempty"`
	StorageNodeID string                       `json:"storage_node_id,omitempty"`
	RackID        string                       `json:"rack_id,omitempty"`
	Quality       storagebackend.NodeQuality   `json:"quality,omitempty"`
	Tiers         []storagebackend.TierStorage `json:"tiers,omitempty"`
}

// ProviderMock은 gluesys-mock 어댑터가 CR 에 쓰는 provider 값이다. CRD 는 실증 키트에도 실리므로 enum 에는 어댑터
// 이름(gluesys-mock) 대신 "mock" 을 둔다.
const ProviderMock = "mock"

// CRProvider는 어댑터 이름을 CRD provider enum 값으로 바꾼다(gluesys-mock → mock, 나머지는 그대로).
func CRProvider(adapter string) string {
	if adapter == storagebackend.AdapterGluesysMock {
		return ProviderMock
	}
	return adapter
}

// StatusFrom은 어댑터 답을 CR status 로 옮긴다(provider = 답한 어댑터 이름, gluesys-mock 은 mock).
func StatusFrom(provider string, ns storagebackend.NodeStorage) NodeStorageStateStatus {
	provider = CRProvider(provider)
	st := NodeStorageStateStatus{
		Provider: provider, Source: ns.Source, Reason: ns.Reason,
		StorageNodeID: ns.StorageNodeID, RackID: ns.RackID, Quality: ns.Quality, Tiers: ns.Tiers,
	}
	if !ns.ObservedAt.IsZero() {
		t := metav1.NewTime(ns.ObservedAt.UTC())
		st.ObservedAt = &t
	}
	return st
}
