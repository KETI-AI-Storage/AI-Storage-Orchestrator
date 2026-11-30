#!/usr/bin/env bash
# render.sh — 티어별 측정 PVC/Job 을 렌더해 표준출력으로 낸다. 적용·실행은 사람이 한다.
#
#   KETI_BENCH_TIER=NVME KETI_BENCH_SC=storage-nvme ./render.sh | kubectl apply -f -
#
# 변수: KETI_BENCH_TIER(필수, 예 NVME/HDD), KETI_BENCH_SC(필수, 그 티어의 StorageClass),
#       KETI_BENCH_NAMESPACE(기본 keti), KETI_BENCH_IMAGE(기본 ghcr.io/xridge/fio:3.35),
#       KETI_BENCH_PVC_SIZE(기본 8Gi), FIO_SIZE(기본 2G), FIO_RUNTIME(기본 60),
#       KETI_BENCH_IMAGE_PULL_POLICY(기본 Never — 오프라인 현장. 인터넷 되는 곳은 IfNotPresent)
set -euo pipefail
TIER=${KETI_BENCH_TIER:?KETI_BENCH_TIER 필요 (예: NVME)}
SC=${KETI_BENCH_SC:?KETI_BENCH_SC 필요 (그 티어의 StorageClass)}
NS=${KETI_BENCH_NAMESPACE:-keti}
IMG=${KETI_BENCH_IMAGE:-ghcr.io/xridge/fio:3.35}
POL=${KETI_BENCH_IMAGE_PULL_POLICY:-Never}
PVC_SIZE=${KETI_BENCH_PVC_SIZE:-8Gi}
SIZE=${FIO_SIZE:-2G}
RUNTIME=${FIO_RUNTIME:-60}
LOWER=$(printf '%s' "$TIER" | tr '[:upper:]' '[:lower:]')
HERE=$(cd "$(dirname "$0")" && pwd)
for f in pvc.yaml job.yaml; do
  sed -e "s|__TIER__|$TIER|g" -e "s|__TIER_LOWER__|$LOWER|g" -e "s|__NAMESPACE__|$NS|g" \
      -e "s|__STORAGE_CLASS__|$SC|g" -e "s|__IMAGE__|$IMG|g" -e "s|__PVC_SIZE__|$PVC_SIZE|g" \
      -e "s|__PULL_POLICY__|$POL|g" -e "s|__PVC__|tier-bench-$LOWER|g" -e "s|__FIO_SIZE__|$SIZE|g" -e "s|__FIO_RUNTIME__|$RUNTIME|g" "$HERE/$f"
  echo "---"
done
