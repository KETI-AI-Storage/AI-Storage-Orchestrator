// Package metrics는 Prometheus의 실제 Pod I/O 관측값을 읽는다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// PrometheusStorageMetricReader는 container filesystem counter로 Pod I/O를 조회한다.
type PrometheusStorageMetricReader struct {
	Endpoint string
	Client   *http.Client
}

// ReadStorageMetrics는 Prometheus가 실제로 제공하는 read/write IOPS와 throughput만 반환한다.
func (r PrometheusStorageMetricReader) ReadStorageMetrics(ctx context.Context, identity StorageIdentity) (StorageMetricObservation, error) {
	namespace, podName, ok := strings.Cut(identity.Pod, "/")
	if !ok || namespace == "" || podName == "" {
		return StorageMetricObservation{}, fmt.Errorf("pod must be namespace/name")
	}
	endpoint := strings.TrimSpace(r.Endpoint)
	if endpoint == "" {
		return StorageMetricObservation{}, fmt.Errorf("prometheus endpoint is not configured")
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	readBPS, err := queryPrometheus(ctx, client, endpoint, fmt.Sprintf(`sum(rate(container_fs_reads_bytes_total{namespace="%s",pod="%s"}[1m]))`, namespace, podName))
	if err != nil {
		return StorageMetricObservation{}, err
	}
	writeBPS, err := queryPrometheus(ctx, client, endpoint, fmt.Sprintf(`sum(rate(container_fs_writes_bytes_total{namespace="%s",pod="%s"}[1m]))`, namespace, podName))
	if err != nil {
		return StorageMetricObservation{}, err
	}
	readIOPS, err := queryPrometheus(ctx, client, endpoint, fmt.Sprintf(`sum(rate(container_fs_reads_total{namespace="%s",pod="%s"}[1m]))`, namespace, podName))
	if err != nil {
		return StorageMetricObservation{}, err
	}
	writeIOPS, err := queryPrometheus(ctx, client, endpoint, fmt.Sprintf(`sum(rate(container_fs_writes_total{namespace="%s",pod="%s"}[1m]))`, namespace, podName))
	if err != nil {
		return StorageMetricObservation{}, err
	}
	return StorageMetricObservation{ReadIOPS: &readIOPS, WriteIOPS: &writeIOPS, ReadThroughputBPS: &readBPS, WriteThroughputBPS: &writeBPS, Source: "prometheus:container_fs", Stale: false}, nil
}

func queryPrometheus(ctx context.Context, client *http.Client, endpoint, query string) (float64, error) {
	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return 0, fmt.Errorf("parse prometheus endpoint: %w", err)
	}
	values := requestURL.Query()
	values.Set("query", query)
	requestURL.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("query prometheus: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("prometheus returned %s", response.Status)
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Value []interface{} `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return 0, fmt.Errorf("decode prometheus response: %w", err)
	}
	if payload.Status != "success" || len(payload.Data.Result) == 0 || len(payload.Data.Result[0].Value) < 2 {
		return 0, fmt.Errorf("prometheus metric unavailable")
	}
	value, ok := payload.Data.Result[0].Value[1].(string)
	if !ok {
		return 0, fmt.Errorf("prometheus metric value is invalid")
	}
	var parsed float64
	if _, err := fmt.Sscan(value, &parsed); err != nil {
		return 0, fmt.Errorf("parse prometheus metric: %w", err)
	}
	return parsed, nil
}
