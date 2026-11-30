package types

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// v2.13 item 7: operator(scaling/loadbalance/caching/provisioning/preemption) 공통 효과 판정 결과.
// 분류 어휘는 migration 과 같다(IMPROVED / NO_EFFECT / DEGRADED / UNKNOWN). 측정하지 못한 값은
// 숫자를 만들지 않고 Value=nil + unavailable_reason 으로 남긴다.

const (
	EffectImproved = "IMPROVED"
	EffectNoEffect = "NO_EFFECT"
	EffectDegraded = "DEGRADED"
	EffectUnknown  = "UNKNOWN"

	// EffectState 는 operator GET 상태에서 효과 판정의 진행 상태다.
	EffectStateNoneRecorded = "none_recorded" // 실제 동작(예: replicas 변경)이 없어 판정하지 않음
	EffectStatePending      = "pending"       // 동작 후 전체 after 구간을 기다리는 중
	EffectStateJudged       = "judged"
)

// OperatorEffectSample 은 판정 근거의 한쪽(before 또는 after) 측정값이다.
type OperatorEffectSample struct {
	Value             *float64               `json:"value,omitempty"`
	Unit              string                 `json:"unit,omitempty"`
	MeasuredAt        *time.Time             `json:"measured_at,omitempty"`
	WindowStart       *time.Time             `json:"window_start,omitempty"`
	UnavailableReason string                 `json:"unavailable_reason,omitempty"`
	Extra             map[string]interface{} `json:"extra,omitempty"`
}

// OK 는 값이 실측됐는지다.
func (s *OperatorEffectSample) OK() bool { return s != nil && s.Value != nil }

// OperatorEffectV1 은 operator 동작 한 건의 효과 판정이다.
type OperatorEffectV1 struct {
	Operator  string `json:"operator"`
	Effect    string `json:"effect"`
	Basis     string `json:"basis"`
	Direction string `json:"direction,omitempty"`
	// Scale 은 비교 방식(points=%p 차이, ratio=변화율)이다.
	Scale        string                `json:"scale,omitempty"`
	Before       *OperatorEffectSample `json:"before,omitempty"`
	After        *OperatorEffectSample `json:"after,omitempty"`
	Gain         *float64              `json:"gain,omitempty"` // 좋아진 쪽이 양수(points 또는 ratio)
	Threshold    *float64              `json:"threshold,omitempty"`
	Verification string                `json:"verification"`
	Reason       string                `json:"reason"`
	ActedAt      *time.Time            `json:"acted_at,omitempty"`
	JudgedAt     *time.Time            `json:"judged_at,omitempty"`
	TraceID      string                `json:"trace_id,omitempty"`
	RulesSource  string                `json:"rules_source,omitempty"`
	// Report 는 v2.13 보고서 규칙 판정 근거(재측정 300초·개선율·±2×SE·비교군)다. legacy 판정이면 없다.
	Report *ReportJudgement `json:"report,omitempty"`
	// v2.13 bundle 1: 실패(DEGRADED) 판정 뒤 롤백 기록 — 필요 여부·상태·사유와 operator 별 스위치(env) 이름.
	// RollbackStatus: not_required | rollback_not_supported(스위치 꺼짐) | rollback_pending | rolled_back |
	// rollback_skipped(되돌리면 안 되는 상태, 예: 사용 중인 claim) | rollback_failed. 빈 값이면 기록 없음(이전 형식).
	RollbackRequired bool   `json:"rollback_required"`
	RollbackStatus   string `json:"rollback_status,omitempty"`
	RollbackReason   string `json:"rollback_reason,omitempty"`
	RollbackSwitch   string `json:"rollback_switch,omitempty"`
}

// RollbackNotRequired 는 판정이 실패(DEGRADED)가 아니어서 롤백하지 않음을 뜻한다(NO_EFFECT·UNKNOWN 포함).
const RollbackNotRequired = "not_required"

// RollbackText 는 [P6] 줄의 rollback 필드다(기록이 없으면 빈 문자열):
//
//	rollback=disabled(<SWITCH>=false) | rollback=rolled_back | rollback=skipped(<사유>) | rollback=rollback_failed(<사유>) | rollback=<status>
func (e *OperatorEffectV1) RollbackText() string {
	if e == nil || e.RollbackStatus == "" {
		return ""
	}
	switch ActionResultStatus(e.RollbackStatus) {
	case ActionResultRollbackNotSupported:
		if e.RollbackSwitch != "" {
			return fmt.Sprintf("rollback=disabled(%s=false)", e.RollbackSwitch)
		}
		return fmt.Sprintf("rollback=rollback_not_supported(%s)", e.RollbackReason)
	case ActionResultRollbackSkipped:
		return fmt.Sprintf("rollback=skipped(%s)", e.RollbackReason)
	case ActionResultRollbackFailed:
		return fmt.Sprintf("rollback=rollback_failed(%s)", e.RollbackReason)
	}
	return "rollback=" + e.RollbackStatus
}

// ReportJudgement 는 보고서 규칙(비교군 보정 기댓값 대비 개선율, ±2×표준오차) 판정 근거다(v2.13).
// Outcome: success(IMPROVED) / failure(DEGRADED) / pending(NO_EFFECT) / unmeasured(UNKNOWN).
type ReportJudgement struct {
	Outcome               string   `json:"outcome"`
	ImprovementRatio      *float64 `json:"improvement_ratio,omitempty"`
	StandardError         *float64 `json:"standard_error,omitempty"`
	Expected              *float64 `json:"expected,omitempty"`
	MeanBefore            *float64 `json:"mean_before,omitempty"`
	MeanAfter             *float64 `json:"mean_after,omitempty"`
	ControlRate           *float64 `json:"control_rate,omitempty"`
	Control               string   `json:"control"`
	SamplesBefore         int      `json:"samples_before"`
	SamplesAfter          int      `json:"samples_after"`
	ImprovementMin        float64  `json:"improvement_min"`
	DegradeMin            float64  `json:"degrade_min"`
	RemeasureAfterSeconds int      `json:"remeasure_after_seconds"`
	// Basis 는 operator 기본 근거와 다른 지표로 판정했을 때만 그 지표 이름이다(v2.13 bundle 1: caching/provisioning 의
	// workload_storage_wait_ratio). 비면 operator 근거(effect.basis)와 같다.
	Basis string `json:"basis,omitempty"`
	// v2.13: 판정에 쓴 원 표본(값 + 측정 시각). 표준오차가 0 이거나 의심스러울 때 표본으로 확인한다.
	// 모두 선택 필드다(이전 형식의 JSON 은 비어 있다). 시각을 알 수 없는 표본(예: 정책 엔진이 넘긴 값)은 t 가 없다.
	BeforeSamples        []ReportSample `json:"before_samples,omitempty"`
	AfterSamples         []ReportSample `json:"after_samples,omitempty"`
	ControlBeforeSamples []ReportSample `json:"control_before_samples,omitempty"`
	ControlAfterSamples  []ReportSample `json:"control_after_samples,omitempty"`
}

// ReportSample 은 보고서 판정 표본 하나다(T = 측정 시각, 모르면 nil).
type ReportSample struct {
	T *time.Time `json:"t,omitempty"`
	V float64    `json:"v"`
}

// NewReportSamples 는 값과 같은 순서의 측정 시각으로 표본 배열을 만든다(시각이 모자라거나 0 이면 t 없음, 값이 없으면 nil).
func NewReportSamples(values []float64, at []time.Time) []ReportSample {
	if len(values) == 0 {
		return nil
	}
	out := make([]ReportSample, len(values))
	for i, v := range values {
		out[i].V = v
		if i < len(at) && !at[i].IsZero() {
			t := at[i]
			out[i].T = &t
		}
	}
	return out
}

func cloneReportSamples(s []ReportSample) []ReportSample {
	if s == nil {
		return nil
	}
	out := make([]ReportSample, len(s))
	for i, x := range s {
		out[i] = ReportSample{T: cloneTime(x.T), V: x.V}
	}
	return out
}

// reportSamplesText 는 [P6] 줄 표기다: 값(유효숫자 4자리)@시각(UTC HH:MM:SS), 쉼표 구분. 시각이 없으면 값만.
func reportSamplesText(s []ReportSample) string {
	parts := make([]string, len(s))
	for i, x := range s {
		parts[i] = strconv.FormatFloat(x.V, 'g', 4, 64)
		if x.T != nil {
			parts[i] += "@" + x.T.UTC().Format("15:04:05")
		}
	}
	return strings.Join(parts, ",")
}

// Clone 은 GET 응답용 깊은 복사다(Extra 맵은 얕게 복사).
func (e *OperatorEffectV1) Clone() *OperatorEffectV1 {
	if e == nil {
		return nil
	}
	c := *e
	c.Before, c.After = e.Before.clone(), e.After.clone()
	c.Gain, c.Threshold = cloneFloat(e.Gain), cloneFloat(e.Threshold)
	c.ActedAt, c.JudgedAt = cloneTime(e.ActedAt), cloneTime(e.JudgedAt)
	c.Report = e.Report.Clone()
	return &c
}

// Clone 은 깊은 복사다.
func (r *ReportJudgement) Clone() *ReportJudgement {
	if r == nil {
		return nil
	}
	c := *r
	c.ImprovementRatio, c.StandardError, c.Expected = cloneFloat(r.ImprovementRatio), cloneFloat(r.StandardError), cloneFloat(r.Expected)
	c.MeanBefore, c.MeanAfter, c.ControlRate = cloneFloat(r.MeanBefore), cloneFloat(r.MeanAfter), cloneFloat(r.ControlRate)
	c.BeforeSamples, c.AfterSamples = cloneReportSamples(r.BeforeSamples), cloneReportSamples(r.AfterSamples)
	c.ControlBeforeSamples, c.ControlAfterSamples = cloneReportSamples(r.ControlBeforeSamples), cloneReportSamples(r.ControlAfterSamples)
	return &c
}

func (s *OperatorEffectSample) clone() *OperatorEffectSample {
	if s == nil {
		return nil
	}
	c := *s
	c.Value = cloneFloat(s.Value)
	c.MeasuredAt, c.WindowStart = cloneTime(s.MeasuredAt), cloneTime(s.WindowStart)
	if s.Extra != nil {
		c.Extra = make(map[string]interface{}, len(s.Extra))
		for k, v := range s.Extra {
			c.Extra[k] = v
		}
	}
	return &c
}

func cloneFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTime(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// SampleText 는 로그용 값 표기다(미측정은 "-").
func SampleText(s *OperatorEffectSample) string {
	if !s.OK() {
		return "-"
	}
	return fmt.Sprintf("%.1f", *s.Value)
}

// P6Line 은 migration P6 줄과 같은 형식의 operator 효과 로그 본문이다(앞의 trace_id=… [P6] 는 호출자가 붙인다):
//
//	<operator> result status=<status> effect=<E> basis=<b> before=<v|-> after=<v|-> verification=<v> [extra] reason="<r>"
//
// extra 는 operator 별 key=value 근거(예: replicas_before=1 replicas_after=3)이며 reason 앞에 들어간다.
// 롤백 기록이 있으면 rollback=<상태>(RollbackText)가 reason 바로 앞에 붙는다.
func (e *OperatorEffectV1) P6Line(status, extra string) string {
	if t := e.Report.Text(); t != "" {
		extra = strings.TrimSpace(extra + " " + t)
	}
	if t := e.RollbackText(); t != "" {
		extra = strings.TrimSpace(extra + " " + t)
	}
	if extra != "" {
		extra += " "
	}
	return fmt.Sprintf("%s result status=%s effect=%s basis=%s before=%s after=%s verification=%s %sreason=%q",
		e.Operator, status, e.Effect, e.Basis, SampleText(e.Before), SampleText(e.After), e.Verification, extra, e.Reason)
}

// Text 는 [P6] 줄에 붙는 보고서 판정 근거다(nil 이면 빈 문자열).
func (r *ReportJudgement) Text() string {
	if r == nil {
		return ""
	}
	pct := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprintf("%+.1f%%", *p*100)
	}
	num := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprintf("%.3g", *p)
	}
	t := fmt.Sprintf("report_outcome=%s improvement=%s se=%s expected=%s control=%q control_rate=%s n_before=%d n_after=%d remeasure_s=%d",
		r.Outcome, pct(r.ImprovementRatio), pct(r.StandardError), num(r.Expected), r.Control, pct(r.ControlRate), r.SamplesBefore, r.SamplesAfter, r.RemeasureAfterSeconds)
	if r.Basis != "" {
		t += " report_basis=" + r.Basis
	}
	for _, f := range []struct {
		key string
		s   []ReportSample
	}{{"before_samples", r.BeforeSamples}, {"after_samples", r.AfterSamples},
		{"control_before_samples", r.ControlBeforeSamples}, {"control_after_samples", r.ControlAfterSamples}} {
		if len(f.s) > 0 {
			t += " " + f.key + "=" + reportSamplesText(f.s)
		}
	}
	return t
}
