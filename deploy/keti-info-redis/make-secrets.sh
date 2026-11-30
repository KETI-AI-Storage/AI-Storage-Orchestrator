#!/usr/bin/env bash
# make-secrets.sh — KETI 정보 Redis 의 Secret 두 개를 만든다.
#
#   ./make-secrets.sh [작업폴더] [네임스페이스]
#     작업폴더   기본 ./keti-info-redis
#     네임스페이스 기본 keti
#
# 하는 일
#   1) 쓰기용(keti-writer)·읽기용(gluesys-reader) 비밀번호를 화면에 안 보이게 입력받는다(read -s, 2회 확인).
#   2) 작업폴더에 users.acl(Redis ACL 파일)을 0600 으로 만든다.
#   3) Secret keti-info-redis-acl (users.acl) 과 keti-info-writer (password) 를 만든다.
#   4) users.acl 을 shred -u 로 지운다.
#
# 안 하는 일
#   - 이미 있는 Secret 을 덮어쓰지 않는다(있으면 멈춘다).
#   - 비밀번호를 인자·환경변수·로그·history 에 남기지 않는다(표준입력으로만 받는다).
#   - 매니페스트는 건드리지 않는다(render.sh 가 따로 한다).
set -euo pipefail

WORKDIR=${1:-./keti-info-redis}
NS=${2:-keti}
ACL_SECRET=keti-info-redis-acl
WRITER_SECRET=keti-info-writer
ACL_FILE="$WORKDIR/users.acl"

command -v kubectl >/dev/null || { echo "kubectl 이 없다"; exit 1; }
command -v shred   >/dev/null || { echo "shred 가 없다(coreutils 필요)"; exit 1; }

kubectl get ns "$NS" >/dev/null 2>&1 || { echo "네임스페이스 $NS 가 없다"; exit 1; }

for s in "$ACL_SECRET" "$WRITER_SECRET"; do
  if kubectl -n "$NS" get secret "$s" >/dev/null 2>&1; then
    echo "Secret $NS/$s 이 이미 있다. 덮어쓰지 않고 멈춘다."
    echo "  바꾸려면 먼저 지운다: kubectl -n $NS delete secret $s"
    exit 1
  fi
done
if [ -e "$ACL_FILE" ]; then
  echo "$ACL_FILE 이 이미 있다. 지우거나 다른 작업폴더를 쓰고 다시 실행한다."
  exit 1
fi

# 비밀번호 입력. Redis ACL 파일은 한 줄 형식이라 공백류를 넣을 수 없다.
ask() { # ask <설명> <결과변수명>
  local label=$1 var=$2 a b
  while :; do
    read -r -s -p "$label 비밀번호: " a; echo
    read -r -s -p "$label 비밀번호(확인): " b; echo
    if [ "$a" != "$b" ]; then echo "  두 입력이 다르다. 다시."; continue; fi
    if [ ${#a} -lt 12 ]; then echo "  12자 이상으로."; continue; fi
    case "$a" in *[[:space:]]*|*"'"*|*'"'*) echo "  공백·따옴표는 쓸 수 없다(ACL 파일 형식)."; continue;; esac
    printf -v "$var" '%s' "$a"
    break
  done
}
WPASS=''; RPASS=''
ask "쓰기용(keti-writer)"     WPASS
ask "읽기용(gluesys-reader)"  RPASS
if [ "$WPASS" = "$RPASS" ]; then echo "두 비밀번호가 같다. 다르게 정한다."; exit 1; fi

mkdir -p "$WORKDIR"
umask 077
cat > "$ACL_FILE" <<ACL
user default off
user keti-writer on >$WPASS ~keti:* +@read +@write +@connection
user gluesys-reader on >$RPASS ~keti:* +ping +get +mget +exists +type +strlen +hget +hmget +hgetall +hkeys +hvals +hlen +hexists +zrange +zrangebyscore +zrevrange +zcard +zscore +zcount +scan +hscan +zscan
ACL
chmod 0600 "$ACL_FILE"

cleanup_acl() { [ -e "$ACL_FILE" ] && shred -u "$ACL_FILE"; }
trap cleanup_acl EXIT

echo "Secret $NS/$ACL_SECRET 생성"
kubectl -n "$NS" create secret generic "$ACL_SECRET" --from-file=users.acl="$ACL_FILE"
echo "Secret $NS/$WRITER_SECRET 생성"
printf '%s' "$WPASS" | kubectl -n "$NS" create secret generic "$WRITER_SECRET" --from-file=password=/dev/stdin

cleanup_acl; trap - EXIT
WPASS=''; RPASS=''
echo
echo "완료. 다음 단계:"
echo "  1) 매니페스트: KETI_INFO_NAMESPACE=$NS KETI_INFO_NODE=<노드> ./render.sh | kubectl apply -f -"
echo "  2) 오케스트레이터 env: KETI_INFO_REDIS_PASSWORD ← secretKeyRef {name: $WRITER_SECRET, key: password}"
echo "  3) 읽기용 비밀번호는 글루시스에 사람이 직접 전달한다(이 스크립트는 어디에도 남기지 않는다)."
