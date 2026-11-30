#!/usr/bin/env bash
# test-integration-local.sh — 4.80 로컬에서 docker 로 Redis 를 띄워 기록기 통합 확인을 1회 돌린다.
#
#   ./test-integration-local.sh
#
# 비밀번호는 실행할 때마다 새로 만들고 파일·로그·git 에 남기지 않는다(환경변수로만 전달).
# 클러스터·실증·글루시스 Redis 는 건드리지 않는다. 끝나면 컨테이너와 임시 파일을 지운다.
set -uo pipefail
NAME=keti-info-redis-localtest
PORT=${PORT:-16379}
IMAGE=${IMAGE:-public.ecr.aws/docker/library/redis:8.2.3-alpine}
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1
  rm -rf "$TMP"
}
trap cleanup EXIT

WPASS=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
RPASS=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
# 점검 전용 관리 계정. 이 스크립트 안에서만 만들고 쓴다(현장 users.acl 에는 넣지 않는다).
APASS=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')

cat > "$TMP/users.acl" <<ACL
user default off
user keti-writer on >$WPASS ~keti:* +@read +@write +@connection
user localadmin on >$APASS ~* &* +@all
user gluesys-reader on >$RPASS ~keti:* +ping +get +mget +exists +type +strlen +hget +hmget +hgetall +hkeys +hvals +hlen +hexists +zrange +zrangebyscore +zrevrange +zcard +zscore +zcount +scan +hscan +zscan
ACL
cat > "$TMP/redis.conf" <<CONF
bind 0.0.0.0
port 6379
protected-mode no
appendonly yes
appendfsync everysec
dir /data
aclfile /etc/redis/acl/users.acl
maxmemory 128mb
maxmemory-policy noeviction
CONF
chmod 0644 "$TMP/users.acl" "$TMP/redis.conf"

echo "[1/5] Redis 기동 (docker, 127.0.0.1:$PORT)"
docker rm -f "$NAME" >/dev/null 2>&1
docker run -d --name "$NAME" -p "127.0.0.1:$PORT:6379" \
  -v "$TMP/redis.conf:/etc/redis/redis.conf:ro" \
  -v "$TMP/users.acl:/etc/redis/acl/users.acl:ro" \
  "$IMAGE" /etc/redis/redis.conf >/dev/null || { echo "docker run 실패"; exit 1; }

echo "[2/5] 기동 대기"
for i in $(seq 1 30); do
  if docker exec "$NAME" redis-cli --user keti-writer --pass "$WPASS" --no-auth-warning ping 2>/dev/null | grep -q PONG; then
    break
  fi
  sleep 1
done

echo "[3/5] 기록기 통합 시험"
cd "$REPO"
KETI_INFO_INTEGRATION_ADDR="127.0.0.1:$PORT" \
KETI_INFO_INTEGRATION_WRITER_USER=keti-writer KETI_INFO_INTEGRATION_WRITER_PASSWORD="$WPASS" \
KETI_INFO_INTEGRATION_READER_USER=gluesys-reader KETI_INFO_INTEGRATION_READER_PASSWORD="$RPASS" \
  nice -n 10 ionice -c3 go test ./pkg/ketiinfo/ -run TestIntegration -count=1 -v 2>&1 | tail -20
rc=${PIPESTATUS[0]}

echo "[4/5] 기록된 키 (쓰기 계정으로 조회)"
docker exec "$NAME" redis-cli --user keti-writer --pass "$WPASS" --no-auth-warning keys 'keti:*' | sort
docker exec "$NAME" redis-cli --user keti-writer --pass "$WPASS" --no-auth-warning zrange keti:index:stages 0 -1

echo "[5/5] 서버 설정 확인 (버전·ACL·AOF·maxmemory)"
rc_cfg=0
# CONFIG/INFO/ACL 은 @admin 이라 keti-writer 로는 못 본다(의도된 최소권한). 점검만 localadmin 으로 한다.
w() { docker exec "$NAME" redis-cli --user localadmin --pass "$APASS" --no-auth-warning "$@" 2>&1; }
expect() { # expect <설명> <기대값> <실제값>
  if [ "$2" = "$3" ]; then echo "  OK   $1 = $3"; else echo "  FAIL $1 = $3 (기대 $2)"; rc_cfg=1; fi
}
echo "  redis_version = $(w info server | tr -d '\r' | sed -n 's/^redis_version://p')"
expect appendonly        yes        "$(w config get appendonly        | tail -1 | tr -d '\r')"
expect appendfsync       everysec   "$(w config get appendfsync       | tail -1 | tr -d '\r')"
expect maxmemory         134217728  "$(w config get maxmemory         | tail -1 | tr -d '\r')"
expect maxmemory-policy  noeviction "$(w config get maxmemory-policy  | tail -1 | tr -d '\r')"
expect aof_enabled       1          "$(w info persistence | tr -d '\r' | sed -n 's/^aof_enabled://p')"
expect aof_last_write    ok         "$(w info persistence | tr -d '\r' | sed -n 's/^aof_last_write_status://p')"
acl=$(w acl list | tr -d '\r')
echo "$acl" | grep -q '^user default off' && echo "  OK   default 계정 비활성" || { echo "  FAIL default 계정이 활성이다"; rc_cfg=1; }
echo "$acl" | grep -q '^user gluesys-reader on' && echo "  OK   gluesys-reader 존재" || { echo "  FAIL gluesys-reader 없음"; rc_cfg=1; }
# 쓰기 거부는 go 통합시험이 NOPERM 으로 확인한다. redis-cli 로도 한 번 더 본다.
den=$(docker exec "$NAME" redis-cli --user gluesys-reader --pass "$RPASS" --no-auth-warning hset keti:dataset:pv-it-1 pvc hacked 2>&1 | tr -d '\r')
case "$den" in *NOPERM*) echo "  OK   gluesys-reader HSET 거부: ${den%% *}";; *) echo "  FAIL gluesys-reader HSET 가 거부되지 않았다: $den"; rc_cfg=1;; esac

[ "$rc" -eq 0 ] && rc=$rc_cfg
exit "$rc"
