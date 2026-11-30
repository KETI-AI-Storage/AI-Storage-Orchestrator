package ketiinfo

// 실제 Redis 를 상대로 하는 통합 확인. 환경변수가 없으면 건너뛴다(평소 go test 는 영향 없음).
//
//	deploy/keti-info-redis/test-integration-local.sh 가 docker 로 Redis 7 을 띄우고
//	KETI_INFO_INTEGRATION_* 를 채워 이 시험을 돌린다. 비밀번호는 그 스크립트가 매번 새로 만들고
//	파일·로그에 남기지 않는다.

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func integrationConfig(t *testing.T) (writer Config, reader Config) {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv("KETI_INFO_INTEGRATION_ADDR"))
	if addr == "" {
		t.Skip("KETI_INFO_INTEGRATION_ADDR 가 없어 통합 확인을 건너뜀")
	}
	return Config{
			Addr: addr, User: os.Getenv("KETI_INFO_INTEGRATION_WRITER_USER"),
			Password: os.Getenv("KETI_INFO_INTEGRATION_WRITER_PASSWORD"), Timeout: 5 * time.Second,
		}, Config{
			Addr: addr, User: os.Getenv("KETI_INFO_INTEGRATION_READER_USER"),
			Password: os.Getenv("KETI_INFO_INTEGRATION_READER_PASSWORD"), Timeout: 5 * time.Second,
		}
}

func TestIntegrationWriteThenReaderCannotWrite(t *testing.T) {
	wcfg, rcfg := integrationConfig(t)
	ctx := context.Background()

	start := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	kube := fake.NewSimpleClientset(
		pvc("ns-it", "train-data", "flexa-sc-lustre", "pv-it-1", corev1.ClaimBound, true),
		stagePod("train-0", "keti-it-job", "wf.step(0)", "wf-uid-it", corev1.PodRunning, start, nil),
	)
	opts := testOptions()
	opts.Redis = wcfg
	p := NewPublisher(kube, opts, func(c context.Context) (Writer, error) { return Dial(c, wcfg) }, log.New(&strings.Builder{}, "", 0))
	if err := p.Sync(ctx); err != nil {
		t.Fatalf("Sync(실제 Redis): %v", err)
	}

	// 쓰기 계정으로 읽어 확인한다.
	wc, err := Dial(ctx, wcfg)
	if err != nil {
		t.Fatalf("writer Dial: %v", err)
	}
	defer wc.Close()
	ds, err := wc.HGetAll(ctx, DatasetKeyPrefix+"pv-it-1")
	if err != nil {
		t.Fatalf("HGETALL dataset: %v", err)
	}
	if ds["lustre_path"] != "/clstvol/k8s/ns-it/pv-it-1" || ds["pvc"] != "train-data" || ds["namespace"] != "ns-it" {
		t.Fatalf("데이터셋 기록이 다르다: %+v", ds)
	}
	st, err := wc.HGetAll(ctx, StageKeyPrefix+"keti-it-job:wf.step_0_")
	if err != nil {
		t.Fatalf("HGETALL stage: %v", err)
	}
	if st["job_name"] != "keti-it-job" || st["stage_id"] != "wf.step_0_" || st["stage_name"] != "wf.step(0)" {
		t.Fatalf("단계 기록이 다르다: %+v", st)
	}
	if st["started_at"] != start.Format(time.RFC3339) || st["finished_at"] != "" {
		t.Fatalf("단계 시각이 다르다: %+v", st)
	}
	if members, err := wc.ZRange(ctx, StageIndexKey); err != nil || len(members) == 0 || members[0] != "keti-it-job:wf.step_0_" {
		t.Fatalf("색인 멤버 = %v err=%v", members, err)
	}

	// 읽기 계정: 읽기는 되고 쓰기는 거부돼야 한다.
	if strings.TrimSpace(rcfg.User) == "" {
		t.Skip("읽기 계정이 설정되지 않아 ACL 확인을 건너뜀")
	}
	rc, err := Dial(ctx, rcfg)
	if err != nil {
		t.Fatalf("reader Dial: %v", err)
	}
	defer rc.Close()
	if got, err := rc.HGetAll(ctx, DatasetKeyPrefix+"pv-it-1"); err != nil || got["pvc"] != "train-data" {
		t.Fatalf("읽기 계정이 읽지 못했다: %+v err=%v", got, err)
	}
	err = rc.HSet(ctx, DatasetKeyPrefix+"pv-it-1", map[string]string{"pvc": "hacked"})
	if err == nil {
		t.Fatal("읽기 계정이 쓰기에 성공했다 — ACL 이 잘못됐다")
	}
	if !strings.Contains(err.Error(), "NOPERM") {
		t.Fatalf("쓰기 거부 사유가 NOPERM 이 아니다: %v", err)
	}
	if err := rc.Del(ctx, DatasetKeyPrefix+"pv-it-1"); err == nil {
		t.Fatal("읽기 계정이 DEL 에 성공했다 — ACL 이 잘못됐다")
	}
	// keti: 밖의 키는 읽기 계정이 건드릴 수 없다.
	if _, err := rc.ZRange(ctx, "other:index"); err == nil {
		t.Fatal("읽기 계정이 keti: 밖 키를 읽었다 — ACL 키 패턴이 잘못됐다")
	}
}
