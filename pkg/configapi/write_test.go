package configapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type writeFake struct {
	fakeBackend
	written  map[string]string // "ns/name#key" → body
	writeErr error
	probeErr error
	records  []ChangeRecord
	recErr   error
}

func (w *writeFake) WriteConfigMapKey(_ context.Context, ns, name, key, body string) error {
	if w.writeErr != nil {
		return w.writeErr
	}
	if w.written == nil {
		w.written = map[string]string{}
	}
	w.written[ns+"/"+name+"#"+key] = body
	if w.cms == nil {
		w.cms = map[string]map[string]string{}
	}
	if w.cms[ns+"/"+name] == nil {
		w.cms[ns+"/"+name] = map[string]string{}
	}
	w.cms[ns+"/"+name][key] = body
	return nil
}

func (w *writeFake) Probe(context.Context) error { return w.probeErr }

func (w *writeFake) Record(_ context.Context, c ChangeRecord) error {
	if w.recErr != nil {
		return w.recErr
	}
	w.records = append(w.records, c)
	return nil
}

func writeService(t *testing.T, w *writeFake, env map[string]string) *Service {
	t.Helper()
	if env == nil {
		env = map[string]string{}
	}
	if _, ok := env[EnvWriteEnabled]; !ok {
		env[EnvWriteEnabled] = "true"
	}
	s := NewService(w, func(k string) string { return env[k] })
	s.SetWriter(w)
	s.SetRecorder(w)
	return s
}

func rulesFile(t *testing.T) (string, *writeFake) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "inefficiency-rules-v1.yaml")
	if err := os.WriteFile(path, []byte(goodRules), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path, &writeFake{fakeBackend: fakeBackend{files: map[string][]byte{path: []byte(goodRules)}}}
}

// 쓰기 스위치가 꺼져 있으면 권한이 있어도 바꾸지 않는다(실증 기본값).
func TestPutRefusedWhenWriteDisabled(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path, EnvWriteEnabled: "false"})
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules,
		Body: []byte(goodRules), Actor: "editor"})
	if !errors.Is(err, ErrWriteDisabled) {
		t.Fatalf("ErrWriteDisabled 를 기대했으나 %v", err)
	}
	if len(w.written) != 0 {
		t.Fatal("아무것도 쓰여서는 안 된다")
	}
}

// If-Match 가 현재 값과 다르면 거부한다(동시 변경을 조용히 덮어쓰지 않는다).
func TestPutConflictOnStaleETag(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules,
		Body: []byte(goodRules), IfMatch: "deadbeef", Actor: "editor"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("ErrConflict 를 기대했으나 %v", err)
	}
	if len(w.written) != 0 {
		t.Fatal("충돌이면 쓰지 않는다")
	}
}

// 잘못된 값은 쓰이지 않고, 이력에 rejected 로 남고, 이전 값이 그대로다.
func TestPutRejectsInvalidBodyAndRecordsIt(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	bad := strings.Replace(goodRules, "node_queue_depth_min: 2", "node_queue_depth_min: 0", 1)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(bad), Actor: "editor"})
	if err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("검증 실패를 기대했으나 %v", err)
	}
	if len(w.written) != 0 {
		t.Fatal("검증에 실패한 본문은 쓰지 않는다")
	}
	if len(w.records) != 1 || w.records[0].Result != "rejected" {
		t.Fatalf("rejected 이력 1건을 기대했으나 %+v", w.records)
	}
	if b, _ := os.ReadFile(path); string(b) != goodRules {
		t.Fatal("이전 값이 그대로여야 한다")
	}
}

// KPI #8 측정 조건에 걸린 기준값은 API 로 바꿀 수 없다(목록은 코드 안에 있고 API 로 못 고친다).
func TestPutRefusesProtectedKeys(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	lower := strings.Replace(goodRules, "storage_wait_ratio_min: 0.2", "storage_wait_ratio_min: 0.05", 1)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(lower), Actor: "editor"})
	if !errors.Is(err, ErrProtectedKey) {
		t.Fatalf("ErrProtectedKey 를 기대했으나 %v", err)
	}
	if !strings.Contains(err.Error(), "storage_wait_ratio_min") {
		t.Fatalf("어느 키인지 말해야 한다: %v", err)
	}
	if len(w.written) != 0 {
		t.Fatal("보호된 키 변경은 쓰지 않는다")
	}
	if len(w.records) != 1 || w.records[0].Result != "rejected" {
		t.Fatalf("rejected 이력이 남아야 한다: %+v", w.records)
	}
	// 보호된 키를 건드리지 않는 변경은 통과한다.
	ok := strings.Replace(goodRules, "metadata_ops_min: 10", "metadata_ops_min: 20", 1)
	if _, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(ok), Actor: "editor"}); err != nil {
		t.Fatalf("보호 키 밖의 변경은 통과해야 한다: %v", err)
	}
}

// 정상 변경: 저장소에 쓰이고 이력에 applied 로 남는다(본문·해시 포함).
func TestPutAppliesAndRecords(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	cur, _ := s.Get(context.Background(), ResInefficiencyRules)
	next := strings.Replace(goodRules, "metadata_ops_min: 10", "metadata_ops_min: 42", 1)
	res, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(next),
		IfMatch: cur.ETag, Actor: "system:serviceaccount:keti:cfg-editor", TraceID: "tr-9"})
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if res.FromSHA256 != cur.SHA256 || res.ToSHA256 == cur.SHA256 {
		t.Fatalf("해시가 맞지 않다: %+v", res)
	}
	got := w.written["kube-system/ai-storage-orchestrator-rules#inefficiency-rules-v1.yaml"]
	if got != next {
		t.Fatalf("저장소에 쓰인 본문이 다르다: %q", got[:40])
	}
	if len(w.records) != 1 || w.records[0].Result != "applied" || w.records[0].Actor != "system:serviceaccount:keti:cfg-editor" {
		t.Fatalf("applied 이력을 기대했으나 %+v", w.records)
	}
	if w.records[0].TraceID != "tr-9" || w.records[0].ToBody != next {
		t.Fatalf("이력 내용이 모자라다: %+v", w.records[0])
	}
}

// 이력을 남길 수 없으면 변경하지 않는다(이력 없는 변경 금지).
func TestPutRefusedWhenHistoryUnavailable(t *testing.T) {
	path, w := rulesFile(t)
	w.probeErr = errors.New("hub down")
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	next := strings.Replace(goodRules, "metadata_ops_min: 10", "metadata_ops_min: 42", 1)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(next), Actor: "editor"})
	if !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("ErrHistoryUnavailable 를 기대했으나 %v", err)
	}
	if len(w.written) != 0 {
		t.Fatal("이력을 못 남기면 쓰지 않는다")
	}
}

// 읽기 전용 리소스는 쓰기 자체가 없다.
func TestPutRefusesReadOnlyResource(t *testing.T) {
	_, w := rulesFile(t)
	s := writeService(t, w, nil)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResPluginWeights, Body: []byte("{}"), Actor: "editor"})
	if !errors.Is(err, ErrReadOnly) {
		t.Fatalf("ErrReadOnly 를 기대했으나 %v", err)
	}
	if len(w.written) != 0 || len(w.records) != 0 {
		t.Fatal("읽기 전용은 쓰기도 이력도 없다")
	}
}

// 쓰기 뒤 이력 기록이 실패하면 변경을 되돌린다(기록 없는 변경을 남기지 않는다).
func TestPutRevertsWhenRecordFails(t *testing.T) {
	path, w := rulesFile(t)
	s := writeService(t, w, map[string]string{"INEFFICIENCY_RULES_PATH": path})
	// 저장소에 현재 값을 넣어 두고(되돌릴 대상), 기록만 실패시킨다.
	if err := w.WriteConfigMapKey(context.Background(), "kube-system", "ai-storage-orchestrator-rules",
		"inefficiency-rules-v1.yaml", goodRules); err != nil {
		t.Fatalf("seed: %v", err)
	}
	w.recErr = errors.New("hub write failed")
	next := strings.Replace(goodRules, "metadata_ops_min: 10", "metadata_ops_min: 42", 1)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResInefficiencyRules, Body: []byte(next), Actor: "editor"})
	if !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("ErrHistoryUnavailable 를 기대했으나 %v", err)
	}
	if got := w.cms["kube-system/ai-storage-orchestrator-rules"]["inefficiency-rules-v1.yaml"]; got != goodRules {
		t.Fatalf("되돌려야 한다: %q", got[:40])
	}
}

// 실행 조건: 예측 기반 자동 이동 게이트만 막는다(KPI #8). 다른 예측 조건은 바꿀 수 있어야 한다.
func TestPutProtectsOnlyPredictedMigration(t *testing.T) {
	w := &writeFake{fakeBackend: fakeBackend{cms: map[string]map[string]string{
		"apollo/runtime-policy": {"policy.json": `{"executionConditions":{"predicted.migration":false,"predicted.autoscale":true}}`},
	}}}
	s := writeService(t, w, map[string]string{"POLICY_RUNTIME_CONFIG_MAP": "runtime-policy"})

	// 증설 조건을 끄는 변경: 통과.
	ok := []byte(`{"executionConditions":{"predicted.migration":false,"predicted.autoscale":false}}`)
	if _, err := s.Put(context.Background(), PutRequest{Resource: ResExecutionCondition, Body: ok, Actor: "editor"}); err != nil {
		t.Fatalf("이동 게이트를 건드리지 않는 변경은 통과해야 한다: %v", err)
	}

	// 이동 게이트를 되돌리는 변경: 거부.
	bad := []byte(`{"executionConditions":{"predicted.migration":true,"predicted.autoscale":false}}`)
	_, err := s.Put(context.Background(), PutRequest{Resource: ResExecutionCondition, Body: bad, Actor: "editor"})
	if !errors.Is(err, ErrProtectedKey) || !strings.Contains(err.Error(), "predicted.migration") {
		t.Fatalf("이동 게이트 변경은 거부돼야 한다: %v", err)
	}
}
