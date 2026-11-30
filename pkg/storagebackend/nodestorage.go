package storagebackend

// v2.13 bundle 3 item 8: 노드 로컬 스토리지 상태 조회(QueryNodeStorage).
//
// 경로: 어댑터 QueryNodeStorage → orchestrator writer(pkg/nodestoragestate, NODE_STORAGE_STATE_ENABLED)
// → NodeStorageState CR status(server-side apply) → 스케줄러 informer 캐시.
//
// lustre·gluesys-api 는 용량·여유만 실측으로 채운다. 없는 필드는 만들지 않는다.
// 현재 나머지 어댑터는 값을 지어내지 않는다:
//   - stub:    source=stub, 모든 품질 missing, 사유 "Gluesys API 미수령"(고정 데이터 파일에도 노드 값은 두지 않는다).
//   - none:    source=none, missing, ErrNotConnected.
//   - mantafs/flexa: source=none, missing, ErrNotConnected + "node-local storage query not implemented" 사유.
// 실측(measured)은 source=backend(연결된 실제 어댑터)이고 필드 품질이 measured 인 값뿐이다.

import (
	"context"
	"time"
)

// SourceNone은 답한 백엔드가 없음을 뜻한다(none/mantafs/flexa 연결 안 됨).
const SourceNone = "none"

// 필드 품질(CRD enum measured|estimated|missing).
const (
	QualityMeasured  = "measured"
	QualityEstimated = "estimated"
	QualityMissing   = "missing"
)

// reasonGluesysNotReceived는 stub 노드 조회 사유다(Gluesys/MantaFS 노드 조회 API 규격 미수령).
const reasonGluesysNotReceived = "Gluesys API 미수령: stub adapter has no node-local storage query; no value is reported (quality=missing)"

// reasonNodeQueryNotImplemented는 mantafs/flexa 노드 조회 사유 앞부분이다.
const reasonNodeQueryNotImplemented = "node-local storage query not implemented"

// NodeQuality는 노드 수준 필드의 품질이다.
type NodeQuality struct {
	StorageNodeID string `json:"storage_node_id,omitempty"`
	RackID        string `json:"rack_id,omitempty"`
}

// TierQuality는 티어 필드별 품질이다.
type TierQuality struct {
	CapacityBytes    string `json:"capacity_bytes,omitempty"`
	FreeBytes        string `json:"free_bytes,omitempty"`
	MaxIOPS          string `json:"max_iops,omitempty"`
	MaxThroughputBps string `json:"max_throughput_bps,omitempty"`
	CacheHitRatio    string `json:"cache_hit_ratio,omitempty"`
	QueueDepth       string `json:"queue_depth,omitempty"`
	LatencyMs        string `json:"latency_ms,omitempty"`
}

// TierStorage는 노드의 티어 하나에 대한 백엔드 답이다. 값이 없으면 nil(0과 구분)이고 품질은 missing 이다.
type TierStorage struct {
	Tier             string      `json:"tier"`
	CapacityBytes    *int64      `json:"capacity_bytes,omitempty"`
	FreeBytes        *int64      `json:"free_bytes,omitempty"`
	MaxIOPS          *int64      `json:"max_iops,omitempty"`
	MaxThroughputBps *int64      `json:"max_throughput_bps,omitempty"`
	CacheHitRatio    *float64    `json:"cache_hit_ratio,omitempty"`
	QueueDepth       *int64      `json:"queue_depth,omitempty"`
	LatencyMs        *float64    `json:"latency_ms,omitempty"`
	Quality          TierQuality `json:"quality,omitempty"`
}

// NodeStorage는 노드 로컬 스토리지 조회 결과다(CR status 의 어댑터 쪽 내용).
type NodeStorage struct {
	Node          string        `json:"-"`
	StorageNodeID string        `json:"storage_node_id,omitempty"`
	RackID        string        `json:"rack_id,omitempty"`
	Source        string        `json:"source"`
	Quality       NodeQuality   `json:"quality,omitempty"`
	Tiers         []TierStorage `json:"tiers,omitempty"`
	ObservedAt    time.Time     `json:"-"`
	Reason        string        `json:"reason,omitempty"`
}

// IsMeasured는 source=backend 이고 measured 품질 필드가 하나라도 있을 때만 true 다.
func (n NodeStorage) IsMeasured() bool {
	if !IsMeasured(n.Source) {
		return false
	}
	if n.Quality.StorageNodeID == QualityMeasured || n.Quality.RackID == QualityMeasured {
		return true
	}
	for _, t := range n.Tiers {
		q := t.Quality
		for _, v := range []string{q.CapacityBytes, q.FreeBytes, q.MaxIOPS, q.MaxThroughputBps, q.CacheHitRatio, q.QueueDepth, q.LatencyMs} {
			if v == QualityMeasured {
				return true
			}
		}
	}
	return false
}

// missingNodeStorage는 값 없는 답(모든 품질 missing)이다. observedAt 은 물어본 시각이다.
func missingNodeStorage(node, source, reason string) NodeStorage {
	return NodeStorage{Node: node, Source: source, Reason: reason, ObservedAt: time.Now(),
		Quality: NodeQuality{StorageNodeID: QualityMissing, RackID: QualityMissing}}
}

// QueryNodeStorage(stub): 고정 데이터로도 노드 값을 만들지 않는다 — source=stub, quality=missing.
func (s *Stub) QueryNodeStorage(_ context.Context, node string) (NodeStorage, error) {
	return missingNodeStorage(node, SourceStub, reasonGluesysNotReceived), nil
}

// QueryNodeStorage(none/mantafs/flexa): 연결 안 됨.
func (n *notConnected) QueryNodeStorage(_ context.Context, node string) (NodeStorage, error) {
	reason := n.reason
	if n.name != AdapterNone {
		reason = reasonNodeQueryNotImplemented + " (" + n.name + "): " + n.reason
	}
	return missingNodeStorage(node, SourceNone, reason), &NotConnectedError{Adapter: n.name, Reason: reason}
}
