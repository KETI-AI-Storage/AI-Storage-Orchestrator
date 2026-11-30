// Package tier는 호스트 Lustre 명령의 제한된 Unix 소켓 위임 경로를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package tier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type lustreRequest struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Pool      string `json:"pool,omitempty"`
}

type lustreResponse struct {
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
	Warning string `json:"warning,omitempty"`
}

// UnixRunner는 같은 노드의 io-observer에 허용된 Lustre 명령을 위임한다.
type UnixRunner struct {
	Socket string
	Client *http.Client
}

// NewUnixRunner는 호스트 명령 위임용 Unix 소켓 클라이언트를 만든다.
func NewUnixRunner(socket string) *UnixRunner {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &UnixRunner{Socket: socket, Client: &http.Client{Transport: transport}}
}

// Run은 getstripe와 migrate 요청만 호스트 에이전트로 전달한다.
func (r *UnixRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, _, err := r.RunWithWarning(ctx, name, args...)
	return out, err
}

// RunWithWarning은 Run과 같고, 에이전트가 붙인 경고(버전 점검 생략 등)를 함께 돌려준다.
func (r *UnixRunner) RunWithWarning(ctx context.Context, name string, args ...string) (string, string, error) {
	q := lustreRequest{}
	if name != "lfs" {
		return "", "", fmt.Errorf("허용되지 않은 Lustre 명령: %s", name)
	}
	switch {
	case len(args) == 3 && args[0] == "getstripe" && args[1] == "-p":
		q.Operation, q.Path = "getstripe", args[2]
	case len(args) == 4 && args[0] == "migrate" && args[1] == "-p":
		q.Operation, q.Pool, q.Path = "migrate", args[2], args[3]
	default:
		return "", "", fmt.Errorf("허용되지 않은 Lustre 인자: %v", args)
	}
	body, err := json.Marshal(q)
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/lustre", strings.NewReader(string(body)))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.Client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("Lustre 노드 에이전트 연결 실패(%s): %w", r.Socket, err)
	}
	defer resp.Body.Close()
	var result lustreResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", fmt.Errorf("Lustre 노드 에이전트 응답 오류: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", result.Warning, fmt.Errorf("Lustre 노드 에이전트: %s", result.Error)
	}
	return result.Output, result.Warning, nil
}

// HostRunner는 호스트 마운트 네임스페이스와 그 루트에서 호스트의 lfs를 실행한다.
type HostRunner struct{}

// hostLfsArgs는 PID 1(hostPID)의 마운트 네임스페이스에 들어가 호스트 PATH의 lfs를 실행하는 nsenter 인자를 만든다.
// --root를 쓰지 않는다: 마운트 네임스페이스 진입 시 루트가 호스트 루트로 바뀌며, 컨테이너의 읽기전용 /host를 루트로 삼지 않는다.
func hostLfsArgs(args ...string) []string {
	cmdArgs := []string{"--target=1", "--mount", "--", "/bin/sh", "-c", "exec \"$(command -v lfs)\" \"$@\"", "sh"}
	return append(cmdArgs, args...)
}

// Run은 컨테이너의 Lustre 라이브러리를 사용하지 않고 호스트의 lfs를 호출한다.
func (HostRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name != "lfs" {
		return "", fmt.Errorf("호스트 명령은 lfs만 허용: %s", name)
	}
	out, err := exec.CommandContext(ctx, "nsenter", hostLfsArgs(args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("호스트 lfs 실행 실패: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

var lustreVersionPattern = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+\b`)

// SkipVersionCheckFlag는 버전 확인 불가 시에만 진행을 허용하는 명시적 override 이름이다(불일치는 허용하지 않음).
const SkipVersionCheckFlag = "FIELD_LUSTRE_SKIP_VERSION_CHECK=1"

// ErrLustreVersionUnverifiable은 lfs 또는 모듈 버전을 읽거나 해석하지 못한 경우다(불일치와 구분).
var ErrLustreVersionUnverifiable = errors.New("Lustre 버전 확인 불가")

// CheckLustreVersions는 호스트 lfs와 로드된 Lustre 모듈의 버전이 같은지 확인한다.
func CheckLustreVersions(tool, module string) error {
	t, m := lustreVersionPattern.FindString(tool), lustreVersionPattern.FindString(module)
	if t == "" || m == "" {
		return fmt.Errorf("%w: 버전 해석 실패 lfs=%q module=%q", ErrLustreVersionUnverifiable, strings.TrimSpace(tool), strings.TrimSpace(module))
	}
	if t != m {
		return fmt.Errorf("Lustre 버전 불일치: lfs=%s module=%s", t, m)
	}
	return nil
}

// LustreModuleVersionPaths는 로드된 Lustre 모듈 버전을 읽을 후보 파일을 순서대로 돌려준다(Lustre 버전별 위치 차이).
func LustreModuleVersionPaths(hostView string) []string {
	return []string{hostView + "/sys/module/lustre/version", hostView + "/sys/fs/lustre/version", hostView + "/proc/fs/lustre/version"}
}

// HostLustreGuard는 호스트 lfs와 로드된 모듈의 버전을 비교한다.
// 확인된 불일치는 항상 오류다. 확인 불가(출력 형식 차이·--version 미지원·모듈 버전 파일 없음)는
// SkipUnverifiable(FIELD_LUSTRE_SKIP_VERSION_CHECK=1)일 때만 경고로 바꿔 통과시킨다.
type HostLustreGuard struct {
	Runner           CommandRunner
	ModulePaths      []string
	SkipUnverifiable bool
}

// Check는 통과 시 경고 문구(override로 점검을 생략한 경우에만 비어 있지 않음)를 돌려준다.
func (g HostLustreGuard) Check(ctx context.Context) (string, error) {
	err := g.compare(ctx)
	if err == nil {
		return "", nil
	}
	if !errors.Is(err, ErrLustreVersionUnverifiable) {
		return "", err
	}
	if !g.SkipUnverifiable {
		return "", fmt.Errorf("%v — 확인 없이 진행하려면 %s(불일치는 허용 안 됨)", err, SkipVersionCheckFlag)
	}
	return fmt.Sprintf("%v — %s로 버전 점검 생략", err, SkipVersionCheckFlag), nil
}

func (g HostLustreGuard) compare(ctx context.Context) error {
	tool, err := g.Runner.Run(ctx, "lfs", "--version")
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("%w: lfs --version 실패: %v", ErrLustreVersionUnverifiable, err)
	}
	for _, p := range g.ModulePaths {
		if module, err := os.ReadFile(p); err == nil {
			return CheckLustreVersions(tool, string(module))
		}
	}
	return fmt.Errorf("%w: 로드된 Lustre 모듈 버전 조회 실패(%s)", ErrLustreVersionUnverifiable, strings.Join(g.ModulePaths, ", "))
}

// ValidateHostLustre는 override 없이 버전을 비교한다(확인 불가도 오류).
func ValidateHostLustre(ctx context.Context, runner CommandRunner, modulePaths ...string) error {
	_, err := HostLustreGuard{Runner: runner, ModulePaths: modulePaths}.Check(ctx)
	return err
}

func lustrePath(root, requested, hostView string) (string, error) {
	if !filepath.IsAbs(requested) {
		return "", fmt.Errorf("Lustre 경로는 절대경로여야 함: %q", requested)
	}
	base, err := filepath.EvalSymlinks(hostView + root)
	if err != nil {
		return "", fmt.Errorf("Lustre 루트 조회 실패: %w", err)
	}
	path, err := filepath.EvalSymlinks(hostView + requested)
	if err != nil {
		return "", fmt.Errorf("Lustre 경로 조회 실패: %w", err)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("Lustre 루트 밖 경로 거부: %q", requested)
	}
	if hostView != "" {
		return strings.TrimPrefix(path, hostView), nil
	}
	return path, nil
}

// StartLustreUnix는 경로와 풀을 제한한 호스트 Lustre 명령 서버를 시작한다.
// precheck가 있으면 migrate 직전마다 실행해 실패 시 이동을 중단한다(시작 후 호스트 Lustre 갱신 대비).
// precheck가 경고를 돌려주면(override로 점검 생략) migrate마다 로그에 남기고 응답 warning에 싣는다.
func StartLustreUnix(ctx context.Context, socket, root, hostView string, runner CommandRunner, gid int, precheck func(context.Context) (string, error)) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0770); err != nil {
		return nil, err
	}
	if gid >= 0 {
		if err := os.Chown(filepath.Dir(socket), -1, gid); err != nil {
			return nil, err
		}
		if err := os.Chmod(filepath.Dir(socket), 0770); err != nil {
			return nil, err
		}
	}
	if st, err := os.Lstat(socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("Lustre 소켓 경로가 일반 파일임: %s", socket)
		}
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if gid >= 0 {
		if err := os.Chown(socket, -1, gid); err != nil {
			listener.Close()
			return nil, err
		}
	}
	if err := os.Chmod(socket, 0660); err != nil {
		listener.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/lustre", func(w http.ResponseWriter, r *http.Request) {
		result := lustreResponse{}
		writeError := func(code int, err error) {
			w.WriteHeader(code)
			result.Error = err.Error()
			_ = json.NewEncoder(w).Encode(result)
		}
		if r.Method != http.MethodPost {
			writeError(http.StatusMethodNotAllowed, fmt.Errorf("POST만 허용"))
			return
		}
		var q lustreRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q); err != nil {
			writeError(http.StatusBadRequest, err)
			return
		}
		path, err := lustrePath(root, q.Path, hostView)
		if err != nil {
			writeError(http.StatusBadRequest, err)
			return
		}
		args := []string{}
		switch q.Operation {
		case "getstripe":
			args = []string{"getstripe", "-p", path}
		case "migrate":
			if q.Pool != "nvmepool" && q.Pool != "coldpool" {
				writeError(http.StatusBadRequest, fmt.Errorf("허용되지 않은 OST 풀: %q", q.Pool))
				return
			}
			if precheck != nil {
				warning, err := precheck(r.Context())
				if err != nil {
					log.Printf("[lustre-agent] migrate 거부 %s → %s: %v", path, q.Pool, err)
					writeError(http.StatusServiceUnavailable, fmt.Errorf("Lustre 점검 실패로 이동 중단: %w", err))
					return
				}
				if warning != "" {
					result.Warning = warning
					log.Printf("[lustre-agent] migrate %s → %s: 경고: %s", path, q.Pool, warning)
				}
			}
			args = []string{"migrate", "-p", q.Pool, path}
		default:
			writeError(http.StatusBadRequest, fmt.Errorf("허용되지 않은 작업: %q", q.Operation))
			return
		}
		result.Output, err = runner.Run(r.Context(), "lfs", args...)
		if err != nil {
			writeError(http.StatusBadGateway, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	stop := func() {
		_ = server.Close()
		_ = os.Remove(socket)
	}
	go func() { <-ctx.Done(); stop() }()
	return stop, nil
}
