package controller

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// InsightController handles workload signature reports from insight-trace sidecars
type InsightController struct {
	// Store active workload signatures
	signatures map[string]*types.WorkloadSignature
	mu         sync.RWMutex

	// Metrics
	totalReports       int64
	reportsByType      map[string]int64
	reportsByNamespace map[string]int64
	lastReportTime     time.Time

	// v2.13 item 6: 파드별 최신 진행 읽기(ns/pod)
	progress map[string]types.ProgressReading
	peak     map[string]float64
}

// NewInsightController creates a new insight controller
func NewInsightController() *InsightController {
	return &InsightController{
		signatures:         make(map[string]*types.WorkloadSignature),
		reportsByType:      make(map[string]int64),
		reportsByNamespace: make(map[string]int64),
		progress:           make(map[string]types.ProgressReading),
		peak:               make(map[string]float64),
	}
}

// ReceiveReport processes an incoming insight report from a sidecar
func (c *InsightController) ReceiveReport(report *types.InsightReport) (*types.InsightReportResponse, error) {
	if report == nil {
		return nil, fmt.Errorf("report cannot be nil")
	}

	if report.PodName == "" || report.PodNamespace == "" {
		return nil, fmt.Errorf("pod_name and pod_namespace are required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Generate key for the workload
	key := fmt.Sprintf("%s/%s", report.PodNamespace, report.PodName)

	// Store or update the signature
	if report.Signature != nil {
		c.signatures[key] = report.Signature

		// Update metrics
		if report.Signature.WorkloadType != "" {
			c.reportsByType[report.Signature.WorkloadType]++
		}
		c.reportsByNamespace[report.PodNamespace]++
	}

	if report.Progress != nil {
		r := *report.Progress
		r.TraceID, r.ReceivedAt = report.TraceID, time.Now()
		c.progress[key] = r
		if r.Status == "measured" && r.RateSamplesPerSec > c.peak[key] {
			c.peak[key] = r.RateSamplesPerSec
		}
		log.Printf("[Insight] progress %s trace=%s status=%s rate=%.2f samples/s epoch=%d/%d reason=%q",
			key, report.TraceID, r.Status, r.RateSamplesPerSec, r.Epoch, r.Epochs, r.Reason)
	}

	c.totalReports++
	c.lastReportTime = time.Now()

	// Log the report
	log.Printf("[Insight] Received report from %s (type=%s, io=%s, cpu=%.1f%%, mem=%.1f%%)",
		key,
		getStringOrDefault(report.Signature, "WorkloadType", "unknown"),
		getStringOrDefault(report.Signature, "IOPattern", "unknown"),
		getFloatOrDefault(report.Signature, "CPUUsagePercent", 0),
		getFloatOrDefault(report.Signature, "MemoryUsagePercent", 0))

	return &types.InsightReportResponse{
		Status:    "received",
		Message:   fmt.Sprintf("Report received for %s", key),
		RequestID: report.TraceID,
	}, nil
}

// GetSignature returns the current signature for a specific workload
func (c *InsightController) GetSignature(namespace, name string) (*types.WorkloadSignature, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	key := fmt.Sprintf("%s/%s", namespace, name)
	sig, exists := c.signatures[key]
	if !exists {
		return nil, fmt.Errorf("signature not found for %s", key)
	}

	return sig, nil
}

// ListSignatures returns all active workload signatures
func (c *InsightController) ListSignatures() []*types.WorkloadSignature {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]*types.WorkloadSignature, 0, len(c.signatures))
	for _, sig := range c.signatures {
		result = append(result, sig)
	}

	return result
}

// GetMetrics returns insight metrics
func (c *InsightController) GetMetrics() *types.InsightMetrics {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Build workload summaries
	summaries := make([]types.WorkloadSummary, 0, len(c.signatures))
	for _, sig := range c.signatures {
		summaries = append(summaries, types.WorkloadSummary{
			PodName:      sig.PodName,
			PodNamespace: sig.PodNamespace,
			WorkloadType: sig.WorkloadType,
			IOPattern:    sig.IOPattern,
			LastUpdated:  sig.LastUpdated,
		})
	}

	// Copy maps to avoid race conditions
	reportsByType := make(map[string]int64)
	for k, v := range c.reportsByType {
		reportsByType[k] = v
	}
	reportsByNamespace := make(map[string]int64)
	for k, v := range c.reportsByNamespace {
		reportsByNamespace[k] = v
	}

	return &types.InsightMetrics{
		TotalReports:       c.totalReports,
		ActiveWorkloads:    len(c.signatures),
		ReportsByType:      reportsByType,
		ReportsByNamespace: reportsByNamespace,
		LastReportTime:     c.lastReportTime,
		WorkloadSummaries:  summaries,
	}
}

// CleanupStaleSignatures removes signatures that haven't been updated recently
func (c *InsightController) CleanupStaleSignatures(maxAge time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	cutoff := time.Now().Add(-maxAge)
	removed := 0

	for key, sig := range c.signatures {
		if sig.LastUpdated.Before(cutoff) {
			delete(c.signatures, key)
			removed++
			log.Printf("[Insight] Cleaned up stale signature for %s", key)
		}
	}

	return removed
}

// Helper functions
func getStringOrDefault(sig *types.WorkloadSignature, field string, defaultVal string) string {
	if sig == nil {
		return defaultVal
	}
	switch field {
	case "WorkloadType":
		if sig.WorkloadType != "" {
			return sig.WorkloadType
		}
	case "IOPattern":
		if sig.IOPattern != "" {
			return sig.IOPattern
		}
	}
	return defaultVal
}

func getFloatOrDefault(sig *types.WorkloadSignature, field string, defaultVal float64) float64 {
	if sig == nil {
		return defaultVal
	}
	switch field {
	case "CPUUsagePercent":
		return sig.CPUUsagePercent
	case "MemoryUsagePercent":
		return sig.MemoryUsagePercent
	}
	return defaultVal
}

// LatestProgress 는 파드의 최신 진행 읽기다(v2.13 item 6).
func (c *InsightController) LatestProgress(namespace, pod string) (types.ProgressReading, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.progress[namespace+"/"+pod]
	return r, ok
}

// ProgressList 는 파드별 최신 진행과 최고 처리율 대비 하락이다(트리거 신호, v2.13 item 6).
func (c *InsightController) ProgressList() []types.ProgressStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]types.ProgressStatus, 0, len(c.progress))
	for key, r := range c.progress {
		ns, pod, _ := strings.Cut(key, "/")
		st := types.ProgressStatus{Namespace: ns, Pod: pod, TraceID: r.TraceID, Latest: r, PeakRate: c.peak[key]}
		if r.Status == "measured" && st.PeakRate > 0 {
			st.DropFromPeak = 1 - r.RateSamplesPerSec/st.PeakRate
		}
		out = append(out, st)
	}
	return out
}
