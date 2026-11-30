// Package metrics는 실제 관측값만 StorageSnapshot으로 조립한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package metrics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// StorageIdentity는 Snapshot 식별과 수집 대상을 결정하는 불변 참조다.
type StorageIdentity struct {
	Pod       string
	Node      string
	PVC       string
	TraceID   string
	ContextID string
}

// StorageMetricObservation은 수집기가 실제로 얻은 값과 출처다.
type StorageMetricObservation struct {
	ReadIOPS                    *float64
	WriteIOPS                   *float64
	ReadThroughputBPS           *float64
	WriteThroughputBPS          *float64
	QueueDepth                  *float64
	CacheHitRatio               *float64
	RWAmplification             *float64
	RereadDiscardRatio          *float64
	SmallFileRatio              *float64
	MetadataOps                 *float64
	TempSpacePeakBytes          *float64
	DecompressionExpansionRatio *float64
	StorageWaitRatio            *float64
	FsyncLatencyMS              *float64
	Source                      string
	// Quality는 관측 출처 신뢰도다. 빈 값이면 measured로 간주하고, scenario provider는 estimated로 설정한다.
	Quality string
	Stale   bool
}

// StorageMetricReader는 실제 telemetry backend에서 관측값을 읽는다.
type StorageMetricReader interface {
	ReadStorageMetrics(ctx context.Context, identity StorageIdentity) (StorageMetricObservation, error)
}

// StorageCollector는 실제 관측값과 파생 가능한 값만 Snapshot으로 변환한다.
type StorageCollector struct {
	Reader StorageMetricReader
	Now    func() time.Time
}

// Collect은 수집 가능한 값만 채우고 나머지는 unavailable 메타데이터로 반환한다.
func (c StorageCollector) Collect(ctx context.Context, identity StorageIdentity) (*types.StorageSnapshotV1, error) {
	if identity.Pod == "" || identity.Node == "" || identity.PVC == "" || identity.TraceID == "" || identity.ContextID == "" {
		return nil, fmt.Errorf("pod, node, pvc, trace_id, and context_id are required")
	}
	if c.Reader == nil {
		return nil, fmt.Errorf("storage metric reader is not configured")
	}
	observation, err := c.Reader.ReadStorageMetrics(ctx, identity)
	if err != nil {
		observation = StorageMetricObservation{Source: "collector-error:" + strings.ReplaceAll(err.Error(), " ", "-"), Stale: true}
	}
	now := time.Now().UTC()
	if c.Now != nil {
		now = c.Now().UTC()
	}
	source := observation.Source
	if source == "" {
		source = "collector-source-not-reported"
	}
	q := normalizeQuality(observation.Quality)
	metrics := types.StorageSnapshotMetrics{
		ReadIOPS: sample(observation.ReadIOPS, source, q, observation.Stale), WriteIOPS: sample(observation.WriteIOPS, source, q, observation.Stale),
		ReadThroughputBPS: sample(observation.ReadThroughputBPS, source, q, observation.Stale), WriteThroughputBPS: sample(observation.WriteThroughputBPS, source, q, observation.Stale),
		QueueDepth: sample(observation.QueueDepth, source, q, observation.Stale), CacheHitRatio: sample(observation.CacheHitRatio, source, q, observation.Stale),
		RWAmplification: sample(observation.RWAmplification, source, q, observation.Stale), RereadDiscardRatio: sample(observation.RereadDiscardRatio, source, q, observation.Stale),
		SmallFileRatio: sample(observation.SmallFileRatio, source, q, observation.Stale), MetadataOps: sample(observation.MetadataOps, source, q, observation.Stale),
		TempSpacePeakBytes: sample(observation.TempSpacePeakBytes, source, q, observation.Stale), DecompressionExpansionRatio: sample(observation.DecompressionExpansionRatio, source, q, observation.Stale),
		StorageWaitRatio: sample(observation.StorageWaitRatio, source, q, observation.Stale), FsyncLatencyMS: sample(observation.FsyncLatencyMS, source, q, observation.Stale),
	}
	metrics.ReadWriteRatio = ratio(observation.ReadIOPS, observation.WriteIOPS, source, q, observation.Stale, "not-derived-without-both-iops")
	metrics.AverageIOSizeBytes = averageIOSize(observation.ReadThroughputBPS, observation.WriteThroughputBPS, observation.ReadIOPS, observation.WriteIOPS, source, q, observation.Stale)
	return &types.StorageSnapshotV1{APIVersion: types.StorageSnapshotAPIVersionV1, SnapshotID: snapshotID(identity), Revision: 1, Pod: identity.Pod, Node: identity.Node, PVC: identity.PVC, TraceID: identity.TraceID, ContextID: identity.ContextID, CollectedAt: now, Metrics: metrics}, nil
}

// normalizeQuality는 값이 존재하는 지표의 quality를 정규화한다. 빈 값은 measured, estimated만 그대로 둔다.
func normalizeQuality(quality string) string {
	if quality == "estimated" {
		return "estimated"
	}
	return "measured"
}

func sample(value *float64, source, presentQuality string, stale bool) types.MetricSample {
	if value == nil {
		return types.MetricSample{Availability: "unavailable", Quality: "missing", Stale: stale, Source: source}
	}
	return types.MetricSample{Value: value, Availability: "available", Quality: presentQuality, Stale: stale, Source: source}
}

func ratio(read, write *float64, source, presentQuality string, stale bool, unavailableSource string) types.MetricSample {
	if read == nil || write == nil || *write == 0 {
		return types.MetricSample{Availability: "unavailable", Quality: "missing", Stale: stale, Source: unavailableSource}
	}
	value := *read / *write
	return sample(&value, source, presentQuality, stale)
}

func averageIOSize(readBPS, writeBPS, readIOPS, writeIOPS *float64, source, presentQuality string, stale bool) types.MetricSample {
	if readBPS == nil || writeBPS == nil || readIOPS == nil || writeIOPS == nil || *readIOPS+*writeIOPS == 0 {
		return types.MetricSample{Availability: "unavailable", Quality: "missing", Stale: stale, Source: "not-derived-without-throughput-and-iops"}
	}
	value := (*readBPS + *writeBPS) / (*readIOPS + *writeIOPS)
	return sample(&value, source, presentQuality, stale)
}

func snapshotID(identity StorageIdentity) string {
	digest := sha256.Sum256([]byte(identity.Pod + "\x00" + identity.Node + "\x00" + identity.PVC + "\x00" + identity.TraceID + "\x00" + identity.ContextID))
	return "snapshot-" + hex.EncodeToString(digest[:12])
}
