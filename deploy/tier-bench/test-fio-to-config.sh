#!/usr/bin/env bash
# fio-to-config.py 단위 시험(실제 fio 실행 없음).
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
PASS=0; FAIL=0
ok(){ PASS=$((PASS+1)); echo "PASS: $1"; }
bad(){ FAIL=$((FAIL+1)); echo "FAIL: $1"; }

out=$(python3 -I "$HERE/fio-to-config.py" --tier nvme "$HERE/testdata/seq_read.json" "$HERE/testdata/rand_read.json")
[ "$(echo "$out" | grep -c .)" = 2 ] && ok "두 값 출력" || bad "출력 줄 수: $out"
echo "$out" | grep -qx 'KETI_TIER_MAX_IOPS_NVME=250000' && ok "무작위 읽기 IOPS" || bad "IOPS: $out"
echo "$out" | grep -qx 'KETI_TIER_MAX_THROUGHPUT_NVME=6507724800' && ok "순차 처리량(bw_bytes)" || bad "처리량: $out"

cm=$(python3 -I "$HERE/fio-to-config.py" --tier HDD --format configmap "$HERE/testdata/seq_read.json")
echo "$cm" | grep -q 'kind: ConfigMap' && ok "configmap 형식" || bad "configmap: $cm"
echo "$cm" | grep -q 'KETI_TIER_MAX_THROUGHPUT_HDD: "6507724800"' && ok "configmap 값" || bad "configmap 값: $cm"
echo "$cm" | grep -q 'KETI_TIER_MAX_IOPS_HDD' && bad "없는 측정값을 지어냈다" || ok "없는 값은 출력 안 함"

empty=$(mktemp); echo '{"jobs":[]}' > "$empty"
python3 -I "$HERE/fio-to-config.py" --tier NVME "$empty" >/dev/null 2>&1 && bad "빈 결과가 성공했다" || ok "빈 결과는 실패로 끝남"
rm -f "$empty"

echo "PASS=$PASS FAIL=$FAIL"
[ "$FAIL" = 0 ]
