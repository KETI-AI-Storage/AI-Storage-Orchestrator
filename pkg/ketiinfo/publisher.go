package ketiinfo

// 기록기: 글루시스가 요청한 두 정보를 KETI 정보 Redis 에 남긴다.
//
//	keti:dataset:<PV 이름>            (Hash)  namespace pvc pv_name lustre_path updated_at
//	keti:index:datasets               (ZSet)  점수=updated_at epoch초, 멤버=PV 이름
//	keti:stage:<job_name>:<stage_id>  (Hash)  job_name workflow_uid stage_id stage_name started_at finished_at
//	keti:index:stages                 (ZSet)  점수=마지막 갱신 epoch초, 멤버="<job_name>:<stage_id>"
//
// 오케스트레이터 본 기능과 분리된 배경 작업이다. Redis 가 죽어도 본 기능에 영향이 없고,
// 쓰기 실패는 로그·카운터로만 남긴다. 글루시스 Redis 에는 접속하지 않는다.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// DatasetKeyPrefix 등은 글루시스와 합의한 키 구조다.
	DatasetKeyPrefix = "keti:dataset:"
	DatasetIndexKey  = "keti:index:datasets"
	StageKeyPrefix   = "keti:stage:"
	StageIndexKey    = "keti:index:stages"

	// 파드에서 읽는 애노테이션(웹훅이 남긴다).
	lustreJobIDAnnotation = "keti.apollo/lustre-jobid"
	workflowUIDAnnotation = "keti.apollo/workflow-uid"
	stageIDAnnotation     = "keti.apollo/stage-id"
	jobNameAnnotation     = "keti.apollo/job-name"

	// stageIDMaxLen은 키에 쓰는 stage_id 길이 상한이다(넘으면 해시로 줄인다).
	stageIDMaxLen = 100
)

// Options는 기록기 설정이다(모두 env, 기본 off).
type Options struct {
	Enabled       bool
	Redis         Config
	DatasetLabel  string
	LustreSCs     []string
	StageSelector string
	Interval      time.Duration
	StageTTL      time.Duration
	LustreRoot    string
}

// Active는 켜져 있고 주소가 있는지다.
func (o Options) Active() bool {
	return o.Enabled && strings.TrimSpace(o.Redis.Addr) != ""
}

// String은 로그용 표현이다. 비밀번호는 설정 여부만 남긴다.
func (o Options) String() string {
	pw := "unset"
	if o.Redis.Password != "" {
		pw = "set"
	}
	return fmt.Sprintf("enabled=%v addr=%s user=%s password=%s interval=%s dataset_label=%s lustre_sc=%s stage_selector=%s stage_ttl=%s lustre_root=%s",
		o.Enabled, o.Redis.Addr, o.Redis.User, pw, o.Interval, o.DatasetLabel, strings.Join(o.LustreSCs, ","), o.StageSelector, o.StageTTL, o.LustreRoot)
}

func envOr(get func(string) string, key, def string) string {
	if v := strings.TrimSpace(get(key)); v != "" {
		return v
	}
	return def
}

func envDur(get func(string) string, key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return def
}

// OptionsFromEnv는 env 에서 설정을 읽는다(기본 off).
func OptionsFromEnv(get func(string) string) Options {
	o := Options{
		Enabled: strings.EqualFold(strings.TrimSpace(get("KETI_INFO_ENABLED")), "true"),
		Redis: Config{
			Addr:     strings.TrimSpace(get("KETI_INFO_REDIS_ADDR")),
			User:     strings.TrimSpace(get("KETI_INFO_REDIS_USER")),
			Password: get("KETI_INFO_REDIS_PASSWORD"),
			Timeout:  envDur(get, "KETI_INFO_TIMEOUT", 3*time.Second),
		},
		DatasetLabel:  envOr(get, "KETI_INFO_DATASET_LABEL", "ai-storage.keti.re.kr/dataset"),
		StageSelector: envOr(get, "KETI_INFO_STAGE_SELECTOR", "ai-storage.keti.io/part-of=kubeflow-pipeline"),
		Interval:      envDur(get, "KETI_INFO_INTERVAL", 30*time.Second),
		StageTTL:      envDur(get, "KETI_INFO_STAGE_TTL", 30*24*time.Hour),
		LustreRoot:    envOr(get, "KETI_INFO_LUSTRE_ROOT", "/clstvol/k8s"),
	}
	for _, sc := range strings.Split(envOr(get, "KETI_INFO_LUSTRE_SC", "flexa-sc-lustre"), ",") {
		if sc = strings.TrimSpace(sc); sc != "" {
			o.LustreSCs = append(o.LustreSCs, sc)
		}
	}
	return o
}

// scMatches는 StorageClass 이름이 설정된 목록(정확 이름 또는 끝의 * 접두 패턴)에 맞는지 본다.
func scMatches(name string, patterns []string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, p := range patterns {
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(name, strings.TrimSuffix(p, "*")) {
				return true
			}
			continue
		}
		if name == p {
			return true
		}
	}
	return false
}

// NormalizeStageID는 stage_id 를 키에 쓸 수 있는 문자로 바꾼다.
// 허용: A-Z a-z 0-9 . _ -  (그 밖의 문자, ':' 와 공백 포함은 '_' 로 바꾼다)
// 100자를 넘으면 앞 91자 + "-" + sha256 앞 8자리로 줄인다(원문은 stage_name 필드에 남는다).
func NormalizeStageID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if len(out) <= stageIDMaxLen {
		return out
	}
	sum := sha256.Sum256([]byte(s))
	return out[:stageIDMaxLen-9] + "-" + hex.EncodeToString(sum[:])[:8]
}

// Dialer는 주기마다 연결을 만든다.
type Dialer func(ctx context.Context) (Writer, error)

// Publisher는 주기마다 현재 상태를 Redis 에 맞춘다(수렴형). 재시작해도 색인을 보고 스스로 정리한다.
type Publisher struct {
	kube kubernetes.Interface
	opts Options
	dial Dialer
	log  *log.Logger
	now  func() time.Time

	// fingerprints는 마지막으로 쓴 내용이다(바뀐 것만 쓴다).
	fingerprints map[string]string
	// failures는 연속 실패 수다(백오프·로그용).
	failures int
	// WriteErrors는 누적 쓰기 실패 수다(카운터).
	WriteErrors int
}

// NewPublisher는 기록기를 만든다. dialer 가 nil 이면 설정으로 실제 Redis 에 붙는다.
func NewPublisher(kube kubernetes.Interface, opts Options, dialer Dialer, logger *log.Logger) *Publisher {
	if logger == nil {
		logger = log.Default()
	}
	if dialer == nil {
		cfg := opts.Redis
		dialer = func(ctx context.Context) (Writer, error) { return Dial(ctx, cfg) }
	}
	if opts.Interval <= 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.StageTTL <= 0 {
		opts.StageTTL = 30 * 24 * time.Hour
	}
	return &Publisher{kube: kube, opts: opts, dial: dialer, log: logger,
		now: func() time.Time { return time.Now().UTC() }, fingerprints: map[string]string{}}
}

// StartFromEnv는 env 가 켜져 있을 때만 기록기를 띄운다(기존 백그라운드 작업과 같은 형태).
func StartFromEnv(ctx context.Context, get func(string) string, kube kubernetes.Interface, logger *log.Logger) (*Publisher, bool) {
	opts := OptionsFromEnv(get)
	if !opts.Active() {
		return nil, false
	}
	p := NewPublisher(kube, opts, nil, logger)
	go p.Start(ctx)
	return p, true
}

// Start는 주기마다 Sync 를 돈다. 실패하면 지수 백오프로 간격을 늘린다(최대 10배).
func (p *Publisher) Start(ctx context.Context) {
	p.log.Printf("[keti-info] publisher start %s", p.opts)
	for {
		wait := p.opts.Interval
		if err := p.Sync(ctx); err != nil {
			p.failures++
			back := time.Duration(1<<uint(min(p.failures-1, 3))) * p.opts.Interval
			if back > 10*p.opts.Interval {
				back = 10 * p.opts.Interval
			}
			wait = back
			p.log.Printf("[keti-info] sync 실패(%d회 연속, 다음 시도 %s 뒤): %v", p.failures, wait, err)
		} else if p.failures > 0 {
			p.log.Printf("[keti-info] sync 회복(연속 실패 %d회 뒤)", p.failures)
			p.failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Sync는 한 주기다. 연결을 열고 데이터셋·단계를 맞춘 뒤 닫는다.
func (p *Publisher) Sync(ctx context.Context) error {
	w, err := p.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	var errs []string
	if err := p.syncDatasets(ctx, w); err != nil {
		p.WriteErrors++
		errs = append(errs, "datasets: "+err.Error())
	}
	if err := p.syncStages(ctx, w); err != nil {
		p.WriteErrors++
		errs = append(errs, "stages: "+err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// changed는 fingerprint 가 달라졌는지 보고 갱신한다(바뀐 것만 쓴다).
func (p *Publisher) changed(key, fingerprint string) bool {
	if p.fingerprints[key] == fingerprint {
		return false
	}
	p.fingerprints[key] = fingerprint
	return true
}

func (p *Publisher) syncDatasets(ctx context.Context, w Writer) error {
	sel := p.opts.DatasetLabel + "=true"
	list, err := p.kube.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return fmt.Errorf("PVC 조회 실패(%s): %w", sel, err)
	}
	now := p.now().UTC()
	desired := map[string]map[string]string{} // PV 이름 → 필드
	for i := range list.Items {
		pvc := &list.Items[i]
		if pvc.Status.Phase != corev1.ClaimBound || strings.TrimSpace(pvc.Spec.VolumeName) == "" {
			p.log.Printf("[keti-info] dataset PVC %s/%s 는 Bound 가 아니라 건너뜀(phase=%s)", pvc.Namespace, pvc.Name, pvc.Status.Phase)
			continue
		}
		sc := ""
		if pvc.Spec.StorageClassName != nil {
			sc = *pvc.Spec.StorageClassName
		}
		if !scMatches(sc, p.opts.LustreSCs) {
			p.log.Printf("[keti-info] dataset PVC %s/%s 의 StorageClass %q 는 Lustre 계열(%s)이 아니라 기록하지 않음",
				pvc.Namespace, pvc.Name, sc, strings.Join(p.opts.LustreSCs, ","))
			continue
		}
		pv := pvc.Spec.VolumeName
		desired[pv] = map[string]string{
			"namespace":   pvc.Namespace,
			"pvc":         pvc.Name,
			"pv_name":     pv,
			"lustre_path": strings.TrimRight(p.opts.LustreRoot, "/") + "/" + pvc.Namespace + "/" + pv,
		}
	}
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if err != nil {
			p.WriteErrors++
		}
	}
	names := make([]string, 0, len(desired))
	for pv := range desired {
		names = append(names, pv)
	}
	sort.Strings(names)
	for _, pv := range names {
		fields := desired[pv]
		key := DatasetKeyPrefix + pv
		fp := fields["namespace"] + "|" + fields["pvc"] + "|" + fields["lustre_path"]
		if !p.changed(key, fp) {
			continue
		}
		fields["updated_at"] = now.Format(time.RFC3339)
		if err := w.HSet(ctx, key, fields); err != nil {
			keep(fmt.Errorf("HSET %s: %w", key, err))
			continue
		}
		keep(w.ZAdd(ctx, DatasetIndexKey, now.Unix(), pv))
	}
	// 색인에 있지만 지금 없는 데이터셋은 정리한다(재시작 후에도 수렴한다).
	members, err := w.ZRange(ctx, DatasetIndexKey)
	if err != nil {
		keep(fmt.Errorf("ZRANGE %s: %w", DatasetIndexKey, err))
		return firstErr
	}
	for _, m := range members {
		if _, ok := desired[m]; ok {
			continue
		}
		p.log.Printf("[keti-info] dataset %s 가 더 이상 없어 정리", m)
		keep(w.Del(ctx, DatasetKeyPrefix+m))
		keep(w.ZRem(ctx, DatasetIndexKey, m))
		delete(p.fingerprints, DatasetKeyPrefix+m)
	}
	return firstErr
}

// stageRecord는 한 단계의 기록이다.
type stageRecord struct {
	jobID, stageID, stageName, workflowUID string
	startedAt, finishedAt                  string
	// attempt는 같은 (job, stage) 가 여러 번 뜬 경우 마지막 시도를 고르는 기준이다.
	attempt time.Time
}

func (s stageRecord) member() string { return s.jobID + ":" + s.stageID }
func (s stageRecord) key() string    { return StageKeyPrefix + s.member() }

func (s stageRecord) fields() map[string]string {
	return map[string]string{
		"job_name":     s.jobID,
		"workflow_uid": s.workflowUID,
		"stage_id":     s.stageID,
		"stage_name":   s.stageName,
		"started_at":   s.startedAt,
		"finished_at":  s.finishedAt,
	}
}

func (s stageRecord) fingerprint() string {
	return strings.Join([]string{s.workflowUID, s.stageName, s.startedAt, s.finishedAt}, "|")
}

// podStageRecord는 파드에서 단계 기록을 만든다. 만들 수 없으면 두 번째 값이 false 다.
func podStageRecord(pod *corev1.Pod) (stageRecord, bool) {
	jobID := strings.TrimSpace(pod.Annotations[lustreJobIDAnnotation])
	if jobID == "" {
		return stageRecord{}, false
	}
	raw := strings.TrimSpace(pod.Annotations[stageIDAnnotation])
	if raw == "" {
		// 단계 애노테이션이 없으면 소유 Job 이름을 쓴다(재시도해도 같은 값이다).
		raw = strings.TrimSpace(pod.Annotations[jobNameAnnotation])
	}
	stageID := NormalizeStageID(raw)
	if stageID == "" {
		return stageRecord{}, false
	}
	rec := stageRecord{
		jobID: jobID, stageID: stageID, stageName: raw,
		workflowUID: strings.TrimSpace(pod.Annotations[workflowUIDAnnotation]),
		attempt:     pod.CreationTimestamp.Time.UTC(),
	}
	if st := pod.Status.StartTime; st != nil {
		rec.startedAt = st.Time.UTC().Format(time.RFC3339)
		if st.Time.After(rec.attempt) {
			rec.attempt = st.Time.UTC()
		}
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		var last time.Time
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.FinishedAt.Time.After(last) {
				last = cs.State.Terminated.FinishedAt.Time
			}
		}
		if last.IsZero() {
			// 종료 시각을 알 수 없으면 비워 둔다(지어내지 않는다).
			return rec, true
		}
		rec.finishedAt = last.UTC().Format(time.RFC3339)
	}
	return rec, true
}

func (p *Publisher) syncStages(ctx context.Context, w Writer) error {
	list, err := p.kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: p.opts.StageSelector})
	if err != nil {
		return fmt.Errorf("파드 조회 실패(%s): %w", p.opts.StageSelector, err)
	}
	now := p.now().UTC()
	// 같은 (job_name, stage_id) 가 여러 번 뜨면(재시도) 마지막 시도를 쓴다.
	best := map[string]stageRecord{}
	for i := range list.Items {
		rec, ok := podStageRecord(&list.Items[i])
		if !ok {
			continue
		}
		if cur, exists := best[rec.member()]; exists && cur.attempt.After(rec.attempt) {
			continue
		}
		best[rec.member()] = rec
	}
	var firstErr error
	keep := func(err error) {
		if err != nil {
			p.WriteErrors++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	members := make([]string, 0, len(best))
	for m := range best {
		members = append(members, m)
	}
	sort.Strings(members)
	for _, m := range members {
		rec := best[m]
		if !p.changed(rec.key(), rec.fingerprint()) {
			continue
		}
		if err := w.HSet(ctx, rec.key(), rec.fields()); err != nil {
			keep(fmt.Errorf("HSET %s: %w", rec.key(), err))
			continue
		}
		keep(w.Expire(ctx, rec.key(), p.opts.StageTTL))
		keep(w.ZAdd(ctx, StageIndexKey, now.Unix(), m))
	}
	// 보관 기간이 지난 색인 항목 정리(해시는 EXPIRE 로 이미 사라진다).
	cutoff := now.Add(-p.opts.StageTTL).Unix()
	if _, err := w.ZRemRangeByScore(ctx, StageIndexKey, "-inf", fmt.Sprintf("%d", cutoff)); err != nil {
		keep(fmt.Errorf("ZREMRANGEBYSCORE %s: %w", StageIndexKey, err))
	}
	return firstErr
}
