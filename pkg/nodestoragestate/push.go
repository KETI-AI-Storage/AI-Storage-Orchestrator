package nodestoragestate

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/storagebackend"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EnvPushToken은 push 인증 토큰이다. 비어 있으면 이 경로는 404 다.
const EnvPushToken = "NODE_STORAGE_PUSH_TOKEN"

// Push는 글루시스(또는 노드 에이전트)가 보낸 노드 상태를 CR 로 쓴다.
// 토큰이 없으면 어떤 본문이든 404 다. 토큰 값은 응답과 로그에 넣지 않는다.
type Push struct {
	Token string
	Apply Applier
}

type pushBody struct {
	Node          string     `json:"node"`
	ObservedAt    string     `json:"observed_at"`
	StorageNodeID string     `json:"storage_node_id"`
	RackID        string     `json:"rack_id"`
	Tiers         []pushTier `json:"tiers"`
}

type pushTier struct {
	Tier          string `json:"tier"`
	CapacityBytes *int64 `json:"capacity_bytes"`
	FreeBytes     *int64 `json:"free_bytes"`
}

// ServeHTTP는 POST /api/v1/node-storage-states 다.
func (p Push) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(p.Token)
	if token == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	got := bearer(r)
	if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if p.Apply == nil {
		http.Error(w, "writer unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "body", http.StatusBadRequest)
		return
	}
	obj, err := DecodePush(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := p.Apply.Apply(r.Context(), obj); err != nil {
		http.Error(w, "apply failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"written"}`))
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const pfx = "Bearer "
	if strings.HasPrefix(h, pfx) {
		return strings.TrimSpace(h[len(pfx):])
	}
	return strings.TrimSpace(r.Header.Get("X-Node-Storage-Token"))
}

// DecodePush는 본문에서 용량·여유만 읽는다. IOPS 등은 받지 않는다.
func DecodePush(body []byte) (NodeStorageState, error) {
	var in pushBody
	if err := json.Unmarshal(body, &in); err != nil {
		return NodeStorageState{}, errors.New("json")
	}
	node := strings.TrimSpace(in.Node)
	if node == "" || strings.Contains(node, "/") || len(node) > 253 {
		return NodeStorageState{}, errors.New("node")
	}
	var tiers []storagebackend.TierStorage
	for _, t := range in.Tiers {
		name := strings.ToUpper(strings.TrimSpace(t.Tier))
		if name != "NVME" && name != "HDD" {
			return NodeStorageState{}, errors.New("tier")
		}
		if t.CapacityBytes == nil || t.FreeBytes == nil {
			return NodeStorageState{}, errors.New("capacity")
		}
		total, free := *t.CapacityBytes, *t.FreeBytes
		tiers = append(tiers, storagebackend.TierStorage{
			Tier: name, CapacityBytes: &total, FreeBytes: &free,
			Quality: storagebackend.TierQuality{
				CapacityBytes: storagebackend.QualityMeasured, FreeBytes: storagebackend.QualityMeasured,
				MaxIOPS: storagebackend.QualityMissing, MaxThroughputBps: storagebackend.QualityMissing,
				CacheHitRatio: storagebackend.QualityMissing, QueueDepth: storagebackend.QualityMissing,
				LatencyMs: storagebackend.QualityMissing,
			},
		})
	}
	if len(tiers) == 0 {
		return NodeStorageState{}, errors.New("tiers")
	}
	observed := time.Now().UTC()
	if in.ObservedAt != "" {
		parsed, err := time.Parse(time.RFC3339, in.ObservedAt)
		if err != nil {
			return NodeStorageState{}, errors.New("observed_at")
		}
		observed = parsed
	}
	ns := storagebackend.NodeStorage{
		Node: node, Source: storagebackend.SourceBackend, ObservedAt: observed,
		StorageNodeID: in.StorageNodeID, RackID: in.RackID, Tiers: tiers,
		Quality: storagebackend.NodeQuality{StorageNodeID: storagebackend.QualityMissing, RackID: storagebackend.QualityMissing},
	}
	if in.StorageNodeID != "" {
		ns.Quality.StorageNodeID = storagebackend.QualityMeasured
	}
	if in.RackID != "" {
		ns.Quality.RackID = storagebackend.QualityMeasured
	}
	return NodeStorageState{
		TypeMeta:   metav1.TypeMeta{APIVersion: APIVersion, Kind: Kind},
		ObjectMeta: metav1.ObjectMeta{Name: node},
		Spec:       NodeStorageStateSpec{NodeName: node},
		Status:     StatusFrom(storagebackend.AdapterPush, ns),
	}, nil
}
