package configapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	jsonUnmarshal = json.Unmarshal
	yamlUnmarshal = yaml.Unmarshal
)

// 변경 경로(INT-07 T4).
//
// 순서: 권한 확인(핸들러) → 리소스 확인 → 쓰기 스위치 → If-Match → 검증 → 보호 키 → 이력 가능 여부 →
// 저장소 쓰기 → 이력 applied. 어느 단계에서 막히든 저장소는 그대로이고, 거부도 이력에 rejected 로 남는다.
// 쓰기는 성공했는데 이력을 남기지 못하면 되돌린다 — 기록 없는 변경을 남기지 않는다.
var (
	// ErrConflict: If-Match 가 현재 값과 다르다(409).
	ErrConflict = errors.New("etag mismatch: config changed since it was read")
	// ErrProtectedKey: 공인인증 값에 걸린 키다(403). 목록은 코드 안에 있고 이 API 로 바꿀 수 없다.
	ErrProtectedKey = errors.New("protected key")
	// ErrHistoryUnavailable: 변경 이력을 남길 수 없다(503). 이력 없는 변경은 하지 않는다.
	ErrHistoryUnavailable = errors.New("config change history unavailable")
	// ErrNotStored: 변경 대상 저장소가 지정되지 않았다(예: 실행 조건 ConfigMap 이름이 비어 있음).
	ErrNotStored = errors.New("no storage configured for this resource")
)

// ChangeRecord 는 허브에 남기는 변경 이력 1건이다(insight-hub /api/v1/config-changes).
type ChangeRecord struct {
	AtUnixMs   int64  `json:"at_unix_ms,omitempty"`
	Actor      string `json:"actor"`
	Module     string `json:"module"`
	Resource   string `json:"resource"`
	FromSHA256 string `json:"from_sha256,omitempty"`
	ToSHA256   string `json:"to_sha256,omitempty"`
	FromBody   string `json:"from_body,omitempty"`
	ToBody     string `json:"to_body,omitempty"`
	Result     string `json:"result"`
	Reason     string `json:"reason,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
}

// Writer 는 설정 저장소에 쓴다(ConfigMap 의 키 1개).
type Writer interface {
	WriteConfigMapKey(ctx context.Context, namespace, name, key, body string) error
}

// Recorder 는 변경 이력을 남긴다. Probe 는 "지금 이력을 남길 수 있는가"를 미리 본다.
type Recorder interface {
	Probe(ctx context.Context) error
	Record(ctx context.Context, c ChangeRecord) error
}

// SetWriter 는 저장소 쓰기를 주입한다(nil 이면 변경이 불가능하다).
func (s *Service) SetWriter(w Writer) { s.writer = w }

// SetRecorder 는 이력 기록기를 주입한다(nil 이면 변경이 불가능하다 — 이력 없는 변경 금지).
func (s *Service) SetRecorder(r Recorder) { s.recorder = r }

// PutRequest 는 변경 요청이다.
type PutRequest struct {
	Resource string
	Body     []byte
	IfMatch  string
	Actor    string
	TraceID  string
}

// PutResult 는 변경 결과다.
type PutResult struct {
	Resource   string `json:"resource"`
	FromSHA256 string `json:"from_sha256"`
	ToSHA256   string `json:"to_sha256"`
	StorageRef string `json:"storage_ref"`
	Note       string `json:"note,omitempty"`
}

// protectedKeys 는 공인인증 값(KPI #7·#8)에 걸려 이 API 로 바꿀 수 없는 키다.
//
// 근거: FIELD-CERTIFIED-VALUES-PROTECTION-v2.13.md 와 실증 프로필 values-field.yaml 의
// "기준값은 낮추지 않는다(대기 비율 0.2 이상, 이용률 0.8 이상 또는 대기열 2 이상)". 이 세 기준값은
// 큐 경합 자동 조치(이동)의 발동 조건이므로, KPI #8 측정 중에 이동이 생기는지 여부를 바꾼다.
// 실행 조건 쪽은 **예측 기반 자동 이동** 게이트만 막는다(KPI #8 이 측정하는 것이 이동이다).
// 다른 예측 조건(증설·재배치 등)은 바꿀 수 있다 — 이 문서는 조건을 끄기만 할 수 있고(값이 있고 false 일 때만 막는다)
// 켜는 쪽은 기존 동작으로 되돌리는 것뿐이므로, 이동만 보호하면 KPI #8 측정 조건이 지켜진다.
// 플러그인 가중치(KPI #7)는 리소스 자체가 읽기 전용이므로 여기 목록이 필요 없다.
var protectedKeys = map[string][]string{
	ResInefficiencyRules: {
		"contention.storage_wait_ratio_min",
		"contention.node_util_ratio_min",
		"contention.node_queue_depth_min",
	},
	ResExecutionCondition: {
		"executionConditions.predicted.migration",
	},
}

// ProtectedKeys 는 리소스의 보호 키 목록이다(문서·조회 응답에 쓴다).
func ProtectedKeys(resource string) []string { return protectedKeys[resource] }

// Put 은 설정을 바꾼다.
func (s *Service) Put(ctx context.Context, req PutRequest) (PutResult, error) {
	r, ok := s.resource(req.Resource)
	if !ok {
		return PutResult{}, ErrUnknownResource
	}
	if !r.Writable {
		return PutResult{}, fmt.Errorf("%w: %s", ErrReadOnly, r.Protected)
	}
	if !WriteEnabled(s.getenv) {
		return PutResult{}, ErrWriteDisabled
	}
	if s.writer == nil || s.recorder == nil {
		return PutResult{}, ErrHistoryUnavailable
	}
	if r.ObjectName == "" {
		return PutResult{}, ErrNotStored
	}
	cur, err := s.Get(ctx, req.Resource)
	if err != nil {
		return PutResult{}, err
	}
	res := PutResult{Resource: r.Name, FromSHA256: cur.SHA256, ToSHA256: sum(req.Body), StorageRef: cur.StorageRef}

	record := func(result, reason string) {
		rec := ChangeRecord{Actor: req.Actor, Module: r.Module, Resource: r.Name,
			FromSHA256: cur.SHA256, ToSHA256: res.ToSHA256, FromBody: cur.Body,
			Result: result, Reason: reason, TraceID: req.TraceID}
		if result != "rejected" {
			rec.ToBody = string(req.Body)
		}
		if err := s.recorder.Record(ctx, rec); err != nil {
			s.logf("[config-api] 이력 기록 실패 resource=%s result=%s: %v", r.Name, result, err)
		}
	}

	// If-Match 는 조회한 뒤 남이 바꿨는지 본다. 비어 있으면 검사하지 않는다(처음 만들 때).
	if req.IfMatch != "" && cur.SHA256 != "" && req.IfMatch != cur.SHA256 {
		return res, fmt.Errorf("%w (current %s)", ErrConflict, cur.SHA256)
	}
	if err := s.Validate(req.Resource, req.Body); err != nil {
		record("rejected", err.Error())
		return res, err
	}
	if key, err := checkProtected(r.Name, cur.Body, string(req.Body)); err != nil {
		record("rejected", err.Error())
		return res, fmt.Errorf("%w: %s", ErrProtectedKey, key)
	}
	// 이력을 남길 수 없으면 아무것도 바꾸지 않는다.
	if err := s.recorder.Probe(ctx); err != nil {
		return res, fmt.Errorf("%w: %v", ErrHistoryUnavailable, err)
	}
	if err := s.writer.WriteConfigMapKey(ctx, r.Namespace, r.ObjectName, r.Key, string(req.Body)); err != nil {
		record("rejected", "저장소 쓰기 실패: "+err.Error())
		return res, err
	}
	rec := ChangeRecord{Actor: req.Actor, Module: r.Module, Resource: r.Name,
		FromSHA256: cur.SHA256, ToSHA256: res.ToSHA256, FromBody: cur.Body, ToBody: string(req.Body),
		Result: "applied", TraceID: req.TraceID}
	if err := s.recorder.Record(ctx, rec); err != nil {
		// 기록 없는 변경을 남기지 않는다 — 되돌린다.
		if cur.Body != "" {
			if rbErr := s.writer.WriteConfigMapKey(ctx, r.Namespace, r.ObjectName, r.Key, cur.Body); rbErr != nil {
				s.logf("[config-api] 되돌리기 실패 resource=%s: %v (저장소를 직접 확인해야 한다)", r.Name, rbErr)
				return res, fmt.Errorf("%w: 기록 실패 후 되돌리기도 실패: %v", ErrHistoryUnavailable, rbErr)
			}
		}
		return res, fmt.Errorf("%w: %v (변경을 되돌렸다)", ErrHistoryUnavailable, err)
	}
	if r.Kind == "file" {
		res.Note = "저장소에 반영됐다. 모듈은 ConfigMap 이 파드에 전파된 뒤(수십 초) 자동으로 다시 읽는다"
	}
	return res, nil
}

// checkProtected 는 보호 키가 바뀌었는지 본다. 바뀌면 그 키 이름과 에러를 돌려준다.
func checkProtected(resource, oldBody, newBody string) (string, error) {
	keys := protectedKeys[resource]
	if len(keys) == 0 {
		return "", nil
	}
	oldVals, err := flatten(resource, oldBody)
	if err != nil {
		return "", nil // 이전 값을 읽을 수 없으면 비교할 수 없다(없는 보호를 주장하지 않는다)
	}
	newVals, err := flatten(resource, newBody)
	if err != nil {
		return "", nil
	}
	for _, pattern := range keys {
		for k := range union(oldVals, newVals) {
			if !keyMatches(pattern, k) {
				continue
			}
			if oldVals[k] != newVals[k] {
				return k, fmt.Errorf("%s 는 공인인증 값(KPI #7·#8) 보호 대상이라 이 API 로 바꿀 수 없다 (%s → %s)",
					k, orNone(oldVals[k]), orNone(newVals[k]))
			}
		}
	}
	return "", nil
}

func orNone(v string) string {
	if v == "" {
		return "(없음)"
	}
	return v
}

func union(a, b map[string]string) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// keyMatches 는 정확한 키 또는 접미 와일드카드(a.b.*)를 본다.
func keyMatches(pattern, key string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(key, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == key
}

// flatten 은 문서를 "a.b.c" → 값(문자열) 로 펼친다(보호 키 비교 전용).
func flatten(resource, body string) (map[string]string, error) {
	if strings.TrimSpace(body) == "" {
		return map[string]string{}, nil
	}
	var doc interface{}
	switch resource {
	case ResExecutionCondition:
		if err := jsonUnmarshal([]byte(body), &doc); err != nil {
			return nil, err
		}
	default:
		if err := yamlUnmarshal([]byte(body), &doc); err != nil {
			return nil, err
		}
	}
	out := map[string]string{}
	walk("", doc, out)
	return out, nil
}

func walk(prefix string, v interface{}, out map[string]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, child := range t {
			walk(join(prefix, k), child, out)
		}
	case map[interface{}]interface{}:
		for k, child := range t {
			walk(join(prefix, fmt.Sprintf("%v", k)), child, out)
		}
	case []interface{}:
		for i, child := range t {
			walk(fmt.Sprintf("%s[%d]", prefix, i), child, out)
		}
	default:
		out[prefix] = fmt.Sprintf("%v", v)
	}
}

func join(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}
