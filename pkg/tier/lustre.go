// Package tier는 PVC의 Lustre OST 풀을 조회하고 마이그레이션 명령을 생성한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// CommandRunner는 외부 명령 실행기다(테스트에서 대체).
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// ExecRunner는 os/exec 기반 실행기다.
type ExecRunner struct{}

// Run은 명령을 실행하고 stdout을 반환한다.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// Lustre는 실증 provider다. PV 경로 → lfs getstripe -p → 풀 → 티어, 쓰기는 lfs setstripe/migrate.
type Lustre struct {
	Client  kubernetes.Interface
	Mapping *Mapping
	Runner  CommandRunner
	History HistoryStore
	Root    string
	// PathOf는 PV에서 Lustre 클라이언트 경로를 얻는다(기본 PVPath). CSI 드라이버별 속성 차이를 흡수한다.
	PathOf func(*corev1.PersistentVolume) string
}

func (l *Lustre) path(pv *corev1.PersistentVolume) string {
	if l.PathOf != nil {
		return l.PathOf(pv)
	}
	return PVPath(pv)
}

func (l *Lustre) getstripePool(ctx context.Context, path string) (string, error) {
	out, err := l.Runner.Run(ctx, "lfs", "getstripe", "-p", path)
	if err != nil {
		return "", fmt.Errorf("lfs getstripe 실패(lfs 미설치 또는 Lustre 미마운트): %w", err)
	}
	return strings.TrimSpace(out), nil
}

// ResolvePVC는 PVC 경로의 OST 풀로 티어를 판정한다.
func (l *Lustre) ResolvePVC(ctx context.Context, ns, name string) (Reading, error) {
	r := Reading{Namespace: ns, PVC: name, Source: SourceLustre, Tier: Unknown, Basis: "lfs-getstripe"}
	pvc, pv, err := lookup(ctx, l.Client, ns, name)
	if err != nil {
		return r, err
	}
	r.StorageClass = scName(pvc, pv)
	if pv == nil {
		r.Reason = "PVC가 아직 PV에 바인딩되지 않아 경로 판정 불가"
		return r, nil
	}
	r.PV, r.Path = pv.Name, l.path(pv)
	if r.Path == "" || !filepath.IsAbs(r.Path) {
		r.Reason = "Lustre PV 경로가 없거나 절대경로가 아님"
		return r, nil
	}
	if l.Root != "" {
		rel, relErr := filepath.Rel(l.Root, r.Path)
		if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			r.Reason = fmt.Sprintf("Lustre PV 경로가 마운트 밖에 있음: %s", r.Path)
			return r, nil
		}
	}
	pool, err := l.getstripePool(ctx, r.Path)
	if err != nil {
		r.Reason = err.Error()
		return r, nil
	}
	r.Pool = pool
	if t, ok := l.Mapping.TierOfPool(pool); ok {
		r.Tier = t
	} else {
		r.Reason = fmt.Sprintf("OST 풀 %q가 매핑 규칙에 없음", pool)
	}
	return r, nil
}

// Move는 lfs migrate로 기존 데이터를 대상 풀로 옮긴다. 기본 dry-run(명령만 기록).
func (l *Lustre) Move(ctx context.Context, req MoveRequest) (MoveRecord, error) {
	now := time.Now().UTC()
	rec := MoveRecord{MigrationID: newMigrationID(req.Namespace, req.PVC, now), Namespace: req.Namespace, PVC: req.PVC, Trigger: req.Trigger, StartedAt: now, Source: SourceLustre}
	cur, err := l.ResolvePVC(ctx, req.Namespace, req.PVC)
	if err != nil {
		return rec, err
	}
	rec.Path, rec.FromTier, rec.FromPool = cur.Path, cur.Tier, cur.Pool
	pool, tier, fold, err := l.Mapping.ForWrite(req.Target)
	if err != nil {
		return rec, err
	}
	rec.ToPool, rec.ToTier, rec.FoldNote = pool, tier, fold
	if cur.Path == "" {
		return rec, fmt.Errorf("pvc %s/%s path unknown: %s", req.Namespace, req.PVC, cur.Reason)
	}
	if cur.Pool == "" {
		return rec, fmt.Errorf("pvc %s/%s Lustre 풀 판정 실패: %s", req.Namespace, req.PVC, cur.Reason)
	}
	cmd := []string{"lfs", "migrate", "-p", pool, cur.Path}
	rec.Commands = []string{strings.Join(cmd, " ")}
	switch {
	case cur.Pool == pool:
		rec.Status = StatusNoop
	case !req.Execute:
		rec.Status = StatusDryRun
	default:
		var runErr error
		if wr, ok := l.Runner.(warningRunner); ok {
			var warning string
			_, warning, runErr = wr.RunWithWarning(ctx, cmd[0], cmd[1:]...)
			rec.Note = warning
		} else {
			_, runErr = l.Runner.Run(ctx, cmd[0], cmd[1:]...)
		}
		if runErr != nil {
			rec.Status, rec.Error = StatusFailed, runErr.Error()
		} else {
			rec.Status = StatusCompleted
		}
	}
	rec.FinishedAt = time.Now().UTC()
	log.Printf("[tier] move %s %s/%s %s(%s)→%s(%s) status=%s source=lustre note=%q", rec.MigrationID, req.Namespace, req.PVC, rec.FromTier, rec.FromPool, rec.ToTier, rec.ToPool, rec.Status, rec.Note)
	if l.History != nil {
		_ = l.History.Record(ctx, rec)
	}
	return rec, nil
}

// warningRunner는 명령 결과와 함께 에이전트 경고(버전 점검 생략 등)를 돌려주는 Runner다(UnixRunner).
type warningRunner interface {
	RunWithWarning(ctx context.Context, name string, args ...string) (string, string, error)
}

// AssignCommand는 새 디렉터리의 기본 풀 지정 명령(lfs setstripe -p)이다.
func AssignCommand(pool, path string) []string { return []string{"lfs", "setstripe", "-p", pool, path} }
