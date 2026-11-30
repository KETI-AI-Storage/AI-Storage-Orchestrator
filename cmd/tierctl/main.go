// tierctl은 티어 provider 운영 도구다. 기본은 모두 dry-run이며 --apply/--execute가 있을 때만 변경한다.
//
//	tierctl resolve <ns/pvc>...                 현재 티어 판정(PVC→PV→라벨/SC→풀→티어)
//	tierctl sync-labels [--apply] <ns/pvc>...   synthetic 판정을 PV 라벨(keti.apollo/*)로 기록(라벨만, spec 불변)
//	tierctl move [--execute --dev-direct] <ns/pvc> <target>  티어 지정·이동(target: NVME/HDD·레거시 L1~S3/Tier1/Tier2/풀 이름)
//	  개발 전용: synthetic PV 라벨을 직접 바꾸며 오케스트레이터의 이동 요청자(TIER_MOVER, 기본 disabled)를 거치지 않는다.
//	  그래서 --execute에는 --dev-direct를 함께 요구한다.
//
// Author: 미정 <미정>
// Created: 2026-10-08
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"ai-storage-orchestrator/pkg/tier"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func refs(args []string) []tier.PVCRef {
	var out []tier.PVCRef
	for _, a := range args {
		ns, name, ok := strings.Cut(a, "/")
		if !ok {
			fmt.Fprintf(os.Stderr, "expected ns/pvc, got %q\n", a)
			os.Exit(2)
		}
		out = append(out, tier.PVCRef{Namespace: ns, Name: name})
	}
	return out
}

func main() {
	kubeconfig := flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig path")
	mappingPath := flag.String("mapping", "configs/tier-mapping-v1.yaml", "tier mapping file")
	historyNS := flag.String("history-namespace", "keti", "namespace for tier move history ConfigMaps")
	apply := flag.Bool("apply", false, "sync-labels: actually patch PV labels")
	execute := flag.Bool("execute", false, "move: actually move (default dry-run)")
	devDirect := flag.Bool("dev-direct", false, "move --execute: 개발 전용 synthetic 직접 라벨 변경임을 확인(TIER_MOVER 우회)")
	flag.Parse()
	args := flag.Args()
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: tierctl [flags] resolve|sync-labels|move ...")
		os.Exit(2)
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = *kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cs := kubernetes.NewForConfigOrDie(cfg)
	m, err := tier.LoadMapping(*mappingPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	syn := &tier.Synthetic{Client: cs, Mapping: m, History: &tier.ConfigMapHistory{Client: cs, Namespace: *historyNS}}
	ctx := context.Background()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	switch args[0] {
	case "resolve":
		for _, r := range refs(args[1:]) {
			got, err := syn.ResolvePVC(ctx, r.Namespace, r.Name)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				continue
			}
			_ = enc.Encode(got)
		}
	case "sync-labels":
		plan, err := syn.SyncPVLabels(ctx, refs(args[1:]), *apply)
		_ = enc.Encode(plan)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if !*apply {
			fmt.Fprintln(os.Stderr, "dry-run: PV를 변경하지 않았습니다(--apply로 적용)")
		}
	case "move":
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: tierctl move [--execute] ns/pvc target")
			os.Exit(2)
		}
		if *execute && !*devDirect {
			fmt.Fprintln(os.Stderr, "tierctl move --execute는 개발 전용 synthetic 직접 변경(TIER_MOVER 우회)이라 --dev-direct가 필요함")
			os.Exit(2)
		}
		r := refs(args[1:2])[0]
		rec, err := syn.Move(ctx, tier.MoveRequest{Namespace: r.Namespace, PVC: r.Name, Target: args[2], Trigger: "tierctl", Execute: *execute})
		_ = enc.Encode(rec)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
		os.Exit(2)
	}
}
