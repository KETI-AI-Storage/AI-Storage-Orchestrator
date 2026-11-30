#!/usr/bin/env bash
# render.sh — 매니페스트의 변수를 채워 표준출력으로 낸다. 적용은 사람이 한다(kubectl apply -f -).
#
#   ./render.sh                 # 기본값으로 렌더
#   ./render.sh | kubectl apply -f -
#
# 변수(모두 env):
#   KETI_INFO_NAMESPACE  기본 keti
#   KETI_INFO_SC         기본 storage-nvme   (PVC storageClassName)
#   KETI_INFO_NODEPORT   기본 30379
#   KETI_INFO_IMAGE      기본 public.ecr.aws/docker/library/redis:8.2.3-alpine
#                        (노드에 반입된 ref 와 정확히 같아야 한다. 현장 <node-name> 에 이 ref 가 있다)
#   KETI_INFO_IMAGE_PULL_POLICY  기본 Never (오프라인 현장). 인터넷 되는 곳은 IfNotPresent
#   KETI_INFO_NODE       기본 비움(노드 지정 안 함). 주면 nodeSelector kubernetes.io/hostname=<값>
#                        예: KETI_INFO_NODE=<node-name>. 그 노드에만 이미지를 반입하면 된다.
#
# 비밀번호는 이 스크립트가 다루지 않는다. Secret keti-info-redis-acl 은 README 의 kubectl 명령으로 따로 만든다.
set -euo pipefail
NS=${KETI_INFO_NAMESPACE:-keti}
SC=${KETI_INFO_SC:-storage-nvme}
PORT=${KETI_INFO_NODEPORT:-30379}
IMG=${KETI_INFO_IMAGE:-public.ecr.aws/docker/library/redis:8.2.3-alpine}
POL=${KETI_INFO_IMAGE_PULL_POLICY:-Never}
NODE=${KETI_INFO_NODE:-}
HERE=$(cd "$(dirname "$0")" && pwd)
# 노드를 지정하면 그 줄을 nodeSelector 두 줄로 바꾸고, 비면 줄을 지운다.
if [ -n "$NODE" ]; then
  NODE_EXPR="s|^__NODE_SELECTOR__$|      nodeSelector:\n        kubernetes.io/hostname: $NODE|"
else
  NODE_EXPR="/^__NODE_SELECTOR__$/d"
fi
for f in 00-pvc.yaml 10-config.yaml 20-deployment.yaml 30-service.yaml; do
  sed -e "s|__NAMESPACE__|$NS|g" -e "s|__STORAGE_CLASS__|$SC|g" \
      -e "s|__NODEPORT__|$PORT|g" -e "s|__IMAGE__|$IMG|g" -e "s|__PULL_POLICY__|$POL|g" \
      -e "$NODE_EXPR" "$HERE/$f"
  echo "---"
done
