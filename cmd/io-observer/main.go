// io-observer는 실제 워크로드 I/O를 관측하는 v2.9 수집기다(합성 I/O를 만들지 않는다).
//
//	--mode=node    : 노드 에이전트(DaemonSet, privileged·hostPID). cgroup io.stat/io.pressure,
//	                 bpftrace(syscall·vfs·block), fanotify mount mark, /sys/block 카운터를 파드별로 제공.
//	--mode=sidecar : 웹훅이 주입하는 관측 사이드카. 공유 PID 네임스페이스의 /proc/<pid>/io, 파드 net/dev,
//	                 볼륨 스캔을 읽고 노드 에이전트 카운터와 합쳐 구간 스냅샷을 오케스트레이터에 보낸다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"ai-storage-orchestrator/pkg/ioobserve"
	"ai-storage-orchestrator/pkg/tier"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second
		}
	}
	return def
}

func main() {
	mode := flag.String("mode", env("IO_OBSERVER_MODE", "sidecar"), "node | sidecar")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	switch *mode {
	case "node":
		runNode(ctx)
	case "sidecar":
		runSidecar(ctx)
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
}

func runNode(ctx context.Context) {
	tracefs := env("TRACEFS_ROOT", "/sys/kernel/tracing")
	if _, err := os.Stat(tracefs + "/events"); err != nil {
		tracefs = "/sys/kernel/debug/tracing"
	}
	interval, _ := strconv.Atoi(env("BPF_INTERVAL_SECONDS", "2"))
	cfg := ioobserve.AgentConfig{
		Node: env("NODE_NAME", ""), ProcRoot: env("HOST_PROC", "/proc"), CgroupRoot: env("HOST_CGROUP", "/sys/fs/cgroup"),
		SysBlock: env("HOST_SYS_BLOCK", "/sys/block"), TracefsRoot: tracefs, BTFPath: env("BTF_PATH", "/sys/kernel/btf/vmlinux"),
		Bpftrace: env("BPFTRACE", "bpftrace"), HostRoot: env("HOST_ROOT", "/host"), Interval: interval, MaxRecent: 100,
		WatcherIdle: envDur("WATCHER_IDLE", 10*time.Minute),
	}
	agent := ioobserve.NewAgent(ctx, cfg)
	if os.Getenv("LUSTRE_AGENT_ENABLED") == "true" {
		guard := tier.HostLustreGuard{Runner: tier.HostRunner{}, ModulePaths: tier.LustreModuleVersionPaths("/host"), SkipUnverifiable: os.Getenv("LUSTRE_SKIP_VERSION_CHECK") == "1"}
		checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		warning, err := guard.Check(checkCtx)
		cancel()
		if err != nil {
			log.Fatalf("[io-observer] Lustre 호스트 점검 실패: %v", err)
		}
		if warning != "" {
			log.Printf("[io-observer] 경고: %s", warning)
		}
		gid, err := strconv.Atoi(env("LUSTRE_SOCKET_GID", "43520"))
		if err != nil {
			log.Fatalf("[io-observer] LUSTRE_SOCKET_GID 형식 오류: %v", err)
		}
		stopLustre, err := tier.StartLustreUnix(ctx, env("LUSTRE_AGENT_SOCKET", "/run/keti-lustre/lustre.sock"), env("LUSTRE_ROOT", "/lustre/agent/clstvol"), "/host", tier.HostRunner{}, gid, guard.Check)
		if err != nil {
			log.Fatalf("[io-observer] Lustre 소켓 시작 실패: %v", err)
		}
		defer stopLustre()
	}
	srv := &http.Server{Addr: env("LISTEN_ADDR", ":9465"), Handler: agent.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("[io-observer] node agent on %s node=%s", srv.Addr, cfg.Node)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func runSidecar(ctx context.Context) {
	annFile := env("PODINFO_ANNOTATIONS", "/etc/keti-podinfo/annotations")
	ann := map[string]string{}
	if b, err := os.ReadFile(annFile); err == nil {
		ann = ioobserve.ParseDownwardAnnotations(string(b))
	}
	pick := func(envKey string, annKeys ...string) string {
		if v := os.Getenv(envKey); v != "" {
			return v
		}
		for _, k := range annKeys {
			if v := ann[k]; v != "" {
				return v
			}
		}
		return ""
	}
	vols, err := ioobserve.ParseVolumeSpecs(pick("VOLUME_MOUNTS", "keti.apollo/volume-mounts"))
	if err != nil {
		log.Printf("[io-observer] %v", err)
	}
	agentURL := ""
	if hip := os.Getenv("HOST_IP"); hip != "" {
		agentURL = "http://" + hip + ":" + env("AGENT_PORT", "9465")
	}
	cfg := ioobserve.SidecarConfig{
		Identity: ioobserve.Identity{
			TraceID: pick("TRACE_ID", "keti.apollo/trace-id"), ContextID: pick("CONTEXT_ID", "keti.apollo/context-id"),
			Namespace: env("POD_NAMESPACE", ""), PodName: env("POD_NAME", ""), Node: env("NODE_NAME", ""), PodUID: env("POD_UID", ""),
			WorkflowUID: pick("WORKFLOW_UID", "keti.apollo/workflow-uid"), StageID: pick("STAGE_ID", "keti.apollo/stage-id"),
			JobName: pick("JOB_NAME", "keti.apollo/job-name"), Volumes: vols,
		},
		// 글루시스 작업 식별자는 웹훅이 남긴 애노테이션으로 찾는다(env 로 덮어쓸 수도 있다).
		LustreJobID: pick("LUSTRE_JOBID", "keti.apollo/lustre-jobid"),
		Gluesys:     ioobserve.GluesysOptionsFromEnv(os.Getenv),
		TierMax:     ioobserve.TierMaxFromEnv(os.Getenv),
		ProcRoot:    env("PROC_ROOT", "/proc"), AgentURL: agentURL, OrchURL: env("ORCH_URL", "http://ai-storage-orchestrator.kube-system.svc.cluster.local:8080"),
		Window: envDur("WINDOW", 60*time.Second), ScanEvery: envDur("SCAN_EVERY", 15*time.Second), SelfPID: os.Getpid(), Profile: ioobserve.ProfileFromEnv(os.Getenv),
	}
	log.Printf("[io-observer] sidecar trace_id=%s pod=%s/%s volumes=%d agent=%s", cfg.Identity.TraceID, cfg.Identity.Namespace, cfg.Identity.PodName, len(vols), agentURL)
	cfg.Run(ctx)
}
