#!/usr/bin/env python3
"""fio 결과(JSON)를 KETI 티어 상한 설정값으로 바꾼다.

사용:
    # kubectl logs 로 받은 출력에서 네 개 JSON 을 파일로 분리해 두고
    ./fio-to-config.py --tier NVME seq_read.json seq_write.json rand_read.json rand_write.json
    ./fio-to-config.py --tier NVME --format configmap *.json > tier-max-configmap.yaml

규칙(이 스크립트가 쓰는 정의):
    max_iops                     = 4KiB 무작위 읽기·쓰기 IOPS 중 큰 값
    max_throughput_bytes_per_sec = 1MiB 순차 읽기·쓰기 처리량(bytes/sec) 중 큰 값

측정값이 없으면 그 항목을 출력하지 않는다(값을 지어내지 않는다). 실행은 하지 않는다 —
현장에서 Job 을 돌려 받은 JSON 을 이 스크립트에 넣는다.
"""
import argparse
import json
import sys


def job_metrics(job):
    """fio job 하나에서 (iops, bytes/sec) 를 읽는다. 읽기·쓰기 중 활동이 있는 쪽을 쓴다."""
    out = []
    for side in ("read", "write"):
        d = job.get(side) or {}
        iops = float(d.get("iops") or 0.0)
        # fio 는 bw 를 KiB/s 로, bw_bytes 를 bytes/s 로 준다. bw_bytes 가 있으면 그것을 쓴다.
        bps = float(d.get("bw_bytes") or (float(d.get("bw") or 0.0) * 1024.0))
        if iops > 0 or bps > 0:
            out.append((iops, bps))
    return out


def collect(paths):
    """파일들에서 (순차 최대 bytes/sec, 무작위 최대 iops) 를 찾는다. 분류는 job 이름과 블록 크기로 한다."""
    seq_bps = 0.0
    rand_iops = 0.0
    for p in paths:
        with open(p, "r", encoding="utf-8") as f:
            doc = json.load(f)
        for job in doc.get("jobs") or []:
            name = (job.get("jobname") or "").lower()
            opts = job.get("job options") or {}
            bs = str(opts.get("bs") or "").lower()
            rw = str(opts.get("rw") or "").lower()
            is_rand = "rand" in name or "rand" in rw
            for iops, bps in job_metrics(job):
                if is_rand or bs in ("4k", "4096"):
                    rand_iops = max(rand_iops, iops)
                else:
                    seq_bps = max(seq_bps, bps)
    return seq_bps, rand_iops


def main():
    ap = argparse.ArgumentParser(description="fio JSON → KETI 티어 상한 설정값")
    ap.add_argument("--tier", required=True, help="티어 이름 (예: NVME, HDD)")
    ap.add_argument("--format", choices=["env", "configmap"], default="env")
    ap.add_argument("--name", default="keti-tier-max", help="configmap 이름")
    ap.add_argument("--namespace", default="keti")
    ap.add_argument("files", nargs="+", help="fio --output-format=json 결과 파일들")
    args = ap.parse_args()

    tier = args.tier.strip().upper()
    seq_bps, rand_iops = collect(args.files)
    values = {}
    if rand_iops > 0:
        values[f"KETI_TIER_MAX_IOPS_{tier}"] = str(int(round(rand_iops)))
    if seq_bps > 0:
        values[f"KETI_TIER_MAX_THROUGHPUT_{tier}"] = str(int(round(seq_bps)))
    if not values:
        print(f"측정값을 찾지 못했다(파일 {len(args.files)}개). 값을 지어내지 않고 아무것도 출력하지 않는다.",
              file=sys.stderr)
        return 1

    if args.format == "env":
        for k in sorted(values):
            print(f"{k}={values[k]}")
        return 0

    print("# fio 측정값에서 만든 티어 상한. 오케스트레이터/io-observer 에 env 로 넣는다.")
    print("apiVersion: v1")
    print("kind: ConfigMap")
    print("metadata:")
    print(f"  name: {args.name}")
    print(f"  namespace: {args.namespace}")
    print("data:")
    for k in sorted(values):
        print(f'  {k}: "{values[k]}"')
    return 0


if __name__ == "__main__":
    sys.exit(main())
