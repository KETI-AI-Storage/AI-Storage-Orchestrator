#!/usr/bin/env bash
# test-make-secrets.sh — make-secrets.sh 를 가짜 kubectl 로 검사한다(클러스터·실증 건드리지 않음).
#
#   ./test-make-secrets.sh
#
# 확인 항목
#   1) 정상 경로: Secret 두 개를 만들고 users.acl 을 남기지 않는다. ACL 내용이 형식에 맞다.
#   2) 비밀번호가 화면·로그에 안 나온다(출력에 비밀번호 문자열이 없다).
#   3) 이미 Secret 이 있으면 덮어쓰지 않고 멈춘다(create 를 호출하지 않는다).
#   4) 입력 확인 불일치·짧은 비밀번호·공백 포함은 거부하고 다시 묻는다.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
PASS=0; FAIL=0
ok()   { echo "  PASS $1"; PASS=$((PASS+1)); }
bad()  { echo "  FAIL $1"; FAIL=$((FAIL+1)); }
chk()  { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 ($3, 기대 $2)"; fi; }

TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin"
# 가짜 kubectl: 호출을 기록하고, EXISTING 에 적힌 Secret 만 있다고 답한다.
cat > "$TMP/bin/kubectl" <<'KC'
#!/usr/bin/env bash
echo "kubectl $*" >> "$KCLOG"
case "$*" in
  "get ns "*) exit 0;;
  "-n "*" get secret "*)
      s=${!#}
      case " ${EXISTING:-} " in *" $s "*) exit 0;; *) exit 1;; esac;;
  *" create secret generic "*)
      # --from-file 로 들어온 파일 내용을 그대로 저장해 둔다(검사용).
      for a in "$@"; do case "$a" in --from-file=users.acl=*) cp "${a#*=*=}" "$KCDIR/captured-users.acl";; esac; done
      case "$*" in *"--from-file=password=/dev/stdin"*) cat > "$KCDIR/captured-password";; esac
      exit 0;;
  *) exit 0;;
esac
KC
chmod +x "$TMP/bin/kubectl"
export PATH="$TMP/bin:$PATH" KCLOG="$TMP/calls.log" KCDIR="$TMP"

WP='writer-pass-1234'
RP='reader-pass-5678'

echo "[1] 정상 경로"
: > "$KCLOG"
out=$(printf '%s\n%s\n%s\n%s\n' "$WP" "$WP" "$RP" "$RP" | bash "$HERE/make-secrets.sh" "$TMP/work" testns 2>&1); rc=$?
chk "종료코드 0" 0 "$rc"
chk "acl Secret 생성 호출" 1 "$(grep -c 'create secret generic keti-info-redis-acl' "$KCLOG")"
chk "writer Secret 생성 호출" 1 "$(grep -c 'create secret generic keti-info-writer' "$KCLOG")"
[ -e "$TMP/work/users.acl" ] && bad "users.acl 이 남았다" || ok "users.acl 을 지웠다"
acl=$(cat "$TMP/captured-users.acl")
chk "ACL 줄 수 3" 3 "$(printf '%s\n' "$acl" | wc -l | tr -d ' ')"
grep -q '^user default off$' <<<"$acl" && ok "default off" || bad "default off 없음"
grep -q "^user keti-writer on >$WP ~keti:\* +@read +@write +@connection$" <<<"$acl" && ok "keti-writer 줄" || bad "keti-writer 줄 형식"
grep -q "^user gluesys-reader on >$RP ~keti:\* +ping " <<<"$acl" && ok "gluesys-reader 줄" || bad "gluesys-reader 줄 형식"
grep -q '\\$' <<<"$acl" && bad "줄바꿈 이음(\\)이 들어갔다 — Redis ACL 파일은 한 줄이어야 한다" || ok "줄 이음 없음"
chk "writer 비밀번호가 Secret 으로 전달" "$WP" "$(cat "$TMP/captured-password")"

echo "[2] 출력에 비밀번호가 없다"
grep -q "$WP" <<<"$out" && bad "쓰기 비밀번호가 출력에 보인다" || ok "쓰기 비밀번호 비노출"
grep -q "$RP" <<<"$out" && bad "읽기 비밀번호가 출력에 보인다" || ok "읽기 비밀번호 비노출"
grep -qE "$WP|$RP" "$KCLOG" && bad "비밀번호가 kubectl 인자에 들어갔다" || ok "kubectl 인자에 비밀번호 없음"

echo "[3] 이미 있는 Secret 은 덮어쓰지 않는다"
: > "$KCLOG"
out2=$(EXISTING=keti-info-redis-acl printf '' ; EXISTING=keti-info-redis-acl bash "$HERE/make-secrets.sh" "$TMP/work2" testns </dev/null 2>&1); rc2=$?
chk "종료코드 1" 1 "$rc2"
chk "create 호출 0회" 0 "$(grep -c 'create secret' "$KCLOG")"
grep -q '이미 있다' <<<"$out2" && ok "이미 있다고 알린다" || bad "안내 문구 없음"
[ -e "$TMP/work2/users.acl" ] && bad "users.acl 을 만들었다" || ok "파일을 만들지 않았다"

echo "[4] 잘못된 입력은 거부하고 다시 묻는다"
: > "$KCLOG"
# 불일치 → 짧음 → 공백 포함 → 정상
out3=$(printf '%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n' \
  "$WP" 'other-pass-1234' 'short' 'short' 'has space pw' 'has space pw' "$WP" "$WP" "$RP" "$RP" \
  | bash "$HERE/make-secrets.sh" "$TMP/work3" testns 2>&1); rc3=$?
chk "종료코드 0" 0 "$rc3"
grep -q '두 입력이 다르다' <<<"$out3" && ok "불일치 거부" || bad "불일치를 안 걸렀다"
grep -q '12자 이상' <<<"$out3" && ok "짧은 비밀번호 거부" || bad "짧은 비밀번호를 받았다"
grep -q '공백·따옴표' <<<"$out3" && ok "공백 포함 거부" || bad "공백 포함을 받았다"

echo "[5] 두 비밀번호가 같으면 멈춘다"
: > "$KCLOG"
out4=$(printf '%s\n%s\n%s\n%s\n' "$WP" "$WP" "$WP" "$WP" | bash "$HERE/make-secrets.sh" "$TMP/work5" testns 2>&1); rc4=$?
chk "종료코드 1" 1 "$rc4"
chk "create 호출 0회" 0 "$(grep -c 'create secret' "$KCLOG")"

echo
echo "PASS=$PASS FAIL=$FAIL"
[ "$FAIL" -eq 0 ]
