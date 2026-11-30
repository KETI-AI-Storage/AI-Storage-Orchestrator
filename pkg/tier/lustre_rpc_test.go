// Package tier는 호스트 Lustre 명령을 Unix 소켓으로 위임하는 경로를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// TestLustreUnixRunner는 허용된 명령만 소켓으로 전달하고 경로 이탈을 막는지 검증한다.
func TestLustreUnixRunner(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "nvmepool", "pv-1")
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "lustre.sock")
	host := &fakeRunner{out: map[string]string{"lfs getstripe -p " + path: "nvmepool\n"}}
	stop, err := StartLustreUnix(context.Background(), socket, root, "", host, -1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewUnixRunner(socket)
	got, err := client.Run(context.Background(), "lfs", "getstripe", "-p", path)
	if err != nil || strings.TrimSpace(got) != "nvmepool" {
		t.Fatalf("getstripe = %q, %v", got, err)
	}
	if _, err := client.Run(context.Background(), "lfs", "migrate", "-p", "coldpool", path); err != nil {
		t.Fatal(err)
	}
	if len(host.calls) != 2 {
		t.Fatalf("host calls = %v", host.calls)
	}
	for _, args := range [][]string{
		{"getstripe", "-p", "/etc"},
		{"migrate", "-p", "badpool", path},
		{"rm", "-rf", path},
	} {
		if _, err := client.Run(context.Background(), "lfs", args...); err == nil {
			t.Fatalf("unsafe operation accepted: %v", args)
		}
	}
	if len(host.calls) != 2 {
		t.Fatalf("unsafe operation reached host: %v", host.calls)
	}
}

// TestLustreHostView는 에이전트가 호스트 루트로 경로를 확인하고 원래 호스트 경로를 실행하는지 검증한다.
func TestLustreHostView(t *testing.T) {
	hostView := t.TempDir()
	root := "/lustre/agent/clstvol"
	path := root + "/coldpool/pv-00"
	if err := os.MkdirAll(hostView+path, 0755); err != nil {
		t.Fatal(err)
	}
	run := &fakeRunner{out: map[string]string{"lfs getstripe -p " + path: "coldpool\n"}}
	socket := filepath.Join(t.TempDir(), "lustre.sock")
	stop, err := StartLustreUnix(context.Background(), socket, root, hostView, run, -1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	out, err := NewUnixRunner(socket).Run(context.Background(), "lfs", "getstripe", "-p", path)
	if err != nil || strings.TrimSpace(out) != "coldpool" {
		t.Fatalf("host path = %q, %v", out, err)
	}
}

// TestLustreVersions는 호스트 도구와 로드된 커널 모듈의 버전 차이를 거부하는지 검증한다.
func TestLustreVersions(t *testing.T) {
	for _, tc := range []struct {
		tool, module string
		wantErr      bool
	}{
		{"lfs 2.15.4", "2.15.4", false},
		{"lfs 2.15.4", "2.15.5", true},
		{"unknown", "2.15.4", true},
	} {
		err := CheckLustreVersions(tc.tool, tc.module)
		if (err != nil) != tc.wantErr {
			t.Fatalf("versions %q / %q: %v", tc.tool, tc.module, err)
		}
	}
}

// TestHostLfsArgs는 호스트 lfs를 컨테이너 루트가 아닌 호스트 마운트 네임스페이스의 루트에서 실행하는지 검증한다.
func TestHostLfsArgs(t *testing.T) {
	got := strings.Join(hostLfsArgs("getstripe", "-p", "/lustre/a"), " ")
	if !strings.HasPrefix(got, "--target=1 --mount -- ") || strings.Contains(got, "--root") {
		t.Fatalf("nsenter args = %q", got)
	}
	if !strings.HasSuffix(got, " sh getstripe -p /lustre/a") {
		t.Fatalf("lfs args not forwarded: %q", got)
	}
}

// TestValidateHostLustreModuleFallback는 lfs --version과 모듈 버전 파일 후보를 순서대로 비교하는지 검증한다.
func TestValidateHostLustreModuleFallback(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	procVersion := filepath.Join(dir, "proc-version")
	if err := os.WriteFile(procVersion, []byte("lustre: 2.15.4\nkernel: patchless_client\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run := &fakeRunner{out: map[string]string{"lfs --version": "lfs 2.15.4\n"}}
	if err := ValidateHostLustre(context.Background(), run, missing, procVersion); err != nil {
		t.Fatalf("fallback module version: %v", err)
	}
	if len(run.calls) != 1 || run.calls[0] != "lfs --version" {
		t.Fatalf("calls = %v", run.calls)
	}
	err := ValidateHostLustre(context.Background(), run, missing)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing module version must fail with paths: %v", err)
	}
	if got := LustreModuleVersionPaths("/host"); len(got) != 3 || got[0] != "/host/sys/module/lustre/version" {
		t.Fatalf("module paths = %v", got)
	}
}

// TestLustreUnixPrecheckBlocksMigrate는 버전 재점검이 실패하면 migrate를 호스트에 보내지 않는지 검증한다.
func TestLustreUnixPrecheckBlocksMigrate(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "coldpool", "pv-00")
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	host := &fakeRunner{out: map[string]string{"lfs getstripe -p " + path: "coldpool\n"}}
	precheck := func(context.Context) (string, error) {
		return "", errors.New("Lustre 버전 불일치: lfs=2.15.4 module=2.15.5")
	}
	socket := filepath.Join(t.TempDir(), "lustre.sock")
	stop, err := StartLustreUnix(context.Background(), socket, root, "", host, -1, precheck)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewUnixRunner(socket)
	if _, err := client.Run(context.Background(), "lfs", "migrate", "-p", "nvmepool", path); err == nil || !strings.Contains(err.Error(), "버전 불일치") {
		t.Fatalf("migrate must stop on version mismatch: %v", err)
	}
	if len(host.calls) != 0 {
		t.Fatalf("migrate reached host despite mismatch: %v", host.calls)
	}
	if _, err := client.Run(context.Background(), "lfs", "getstripe", "-p", path); err != nil {
		t.Fatalf("read-only getstripe should still work: %v", err)
	}
}

// TestHostLustreGuard는 버전 확인 불가는 override로만 통과하고, 확인된 불일치는 override와 무관하게 중단하는지 검증한다.
func TestHostLustreGuard(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "version")
	if err := os.WriteFile(module, []byte("2.15.4\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tool string
		toolErr    error
		modules    []string
		skip       bool
		wantErr    string
		wantWarn   bool
	}{
		{name: "일치", tool: "lfs 2.15.4", modules: []string{module}},
		{name: "불일치", tool: "lfs 2.15.5", modules: []string{module}, wantErr: "버전 불일치"},
		{name: "불일치+override", tool: "lfs 2.15.5", modules: []string{module}, skip: true, wantErr: "버전 불일치"},
		{name: "파싱불가", tool: "lfs version unknown", modules: []string{module}, wantErr: "FIELD_LUSTRE_SKIP_VERSION_CHECK=1"},
		{name: "파싱불가+override", tool: "lfs version unknown", modules: []string{module}, skip: true, wantWarn: true},
		{name: "--version 실패+override", toolErr: errors.New("unknown option"), modules: []string{module}, skip: true, wantWarn: true},
		{name: "모듈파일없음", tool: "lfs 2.15.4", modules: []string{filepath.Join(dir, "none")}, wantErr: "버전 확인 불가"},
		{name: "모듈파일없음+override", tool: "lfs 2.15.4", modules: []string{filepath.Join(dir, "none")}, skip: true, wantWarn: true},
	} {
		run := &fakeRunner{out: map[string]string{"lfs --version": tc.tool}, err: tc.toolErr}
		g := HostLustreGuard{Runner: run, ModulePaths: tc.modules, SkipUnverifiable: tc.skip}
		warn, err := g.Check(context.Background())
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected err %v", tc.name, err)
		}
		if tc.wantWarn != (warn != "") || (tc.wantWarn && !strings.Contains(warn, "FIELD_LUSTRE_SKIP_VERSION_CHECK=1")) {
			t.Fatalf("%s: warning = %q", tc.name, warn)
		}
	}
}

// TestLustreUnixOverrideWarningReachesMoveRecord는 override 경고가 migrate 응답과 이동 이력 note에 남는지 검증한다.
func TestLustreUnixOverrideWarningReachesMoveRecord(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "nvmepool", "pv-00")
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	host := &fakeRunner{out: map[string]string{"lfs getstripe -p " + path: "nvmepool\n"}}
	warning := "Lustre 버전 확인 불가 — FIELD_LUSTRE_SKIP_VERSION_CHECK=1로 점검 생략"
	precheck := func(context.Context) (string, error) { return warning, nil }
	socket := filepath.Join(t.TempDir(), "lustre.sock")
	stop, err := StartLustreUnix(context.Background(), socket, root, "", host, -1, precheck)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewUnixRunner(socket)
	_, warn, err := client.RunWithWarning(context.Background(), "lfs", "migrate", "-p", "coldpool", path)
	if err != nil || warn != warning {
		t.Fatalf("migrate warning = %q, %v", warn, err)
	}
	l := &Lustre{Client: cluster(), Mapping: mapping(t), Runner: client, Root: root, PathOf: func(*corev1.PersistentVolume) string { return path }}
	rec, err := l.Move(context.Background(), MoveRequest{Namespace: ns, PVC: "t-l2", Target: "L3", Execute: true})
	if err != nil || rec.Status != StatusCompleted || !strings.Contains(rec.Note, "FIELD_LUSTRE_SKIP_VERSION_CHECK=1") {
		t.Fatalf("move = %+v, %v", rec, err)
	}
}
