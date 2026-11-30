#!/usr/bin/env bash
# full-run-log.sh — source me. Every measurement script writes its ENTIRE run (stdout + stderr, exactly as on screen,
# first line to last) into ONE file, full-run.log, in its result folder, while it runs (tee): an interrupted run keeps
# what it printed. Header: start time, command, workspace commit, image tags of the platform deployments.
#   frl_start <result dir> "$@"     # call once, as early as the result folder is known
#   frl_end                         # call from the script's EXIT trap (frl_start installs one if the script has none)
# No user names, Git IDs, hosts, IPs or tokens are written by this header.
frl_start() {
  local dir="$1"; shift
  mkdir -p "$dir"
  FRL_LOG="$dir/full-run.log"
  exec > >(tee -a "$FRL_LOG") 2>&1
  echo "=== full-run.log — $(basename "$0")"
  echo "start: $(date -Is)"
  echo "command: $(basename "$0") ${FRL_CMDLINE:-$*}"
  local here; here="$(dirname "${BASH_SOURCE[0]}")"
  if git -C "$here" rev-parse --short HEAD >/dev/null 2>&1; then
    echo "workspace commit: $(git -C "$here" rev-parse --abbrev-ref HEAD)@$(git -C "$here" rev-parse --short HEAD)"
  else
    echo "workspace commit: n/a (no git checkout)${KIT_DIR:+; kit $(grep -m1 '^# tag=' "$KIT_DIR/BUILD-INFO.txt" 2>/dev/null | sed 's/ host=.*//; s/^# //')}"
  fi
  echo "images:"
  kubectl get deploy -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}={.spec.template.spec.containers[0].image}{"\n"}{end}' 2>/dev/null \
    | grep -E 'scheduler|scheduling-policy-engine|forecaster|orchestrat|insight-hub|webhook' | sed 's/^/  /'
  echo "==="
  trap frl_end EXIT
}
frl_end() {
  local rc=$?
  echo "end: $(date -Is) exit=$rc"
}
