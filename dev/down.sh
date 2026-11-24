#!/usr/bin/env bash
# Stop swaposd. State is kept unless --purge is given.
# Usage: dev/down.sh [--purge [--yes]]
set -euo pipefail
set +x
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

purge=0
yes=0
for a in "$@"; do
  case "$a" in
    --purge) purge=1 ;;
    --yes) yes=1 ;;
    *) die "usage: dev/down.sh [--purge [--yes]]" ;;
  esac
done
[ "$yes" = 0 ] || [ "$purge" = 1 ] || die "--yes only makes sense with --purge"

if daemon_running; then
  pid="$(cat "$PID_FILE")"
  kill -TERM "$pid"
  for _ in $(seq 1 40); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 0.25
  done
  if kill -0 "$pid" 2>/dev/null; then
    info "swaposd did not stop within 10 s; sending SIGKILL"
    kill -KILL "$pid" 2>/dev/null || true
    sleep 0.5
  fi
  info "swaposd stopped"
elif [ -f "$PID_FILE" ]; then
  info "stale pid file (no swaposd process); removing it"
else
  info "swaposd is not running"
fi
rm -f "$PID_FILE"

if [ "$purge" = 1 ]; then
  # Refuse anything that is not exactly <repo>/dev/.run, a real directory.
  [ "$(basename "$RUN_DIR")" = ".run" ] && [ "$(basename "$(dirname "$RUN_DIR")")" = "dev" ] ||
    die "refusing to purge unexpected path $RUN_DIR"
  [ -d "$RUN_DIR" ] && [ ! -L "$RUN_DIR" ] || {
    info "nothing to purge"
    exit 0
  }
  if [ "$yes" = 0 ]; then
    info "This deletes $RUN_DIR: state, jobs, logs, binaries and the stored test logins."
    printf 'Type "purge" to continue: '
    read -r answer || answer=""
    [ "$answer" = "purge" ] || die "aborted, nothing deleted"
  fi
  rm -rf -- "$RUN_DIR"
  info "removed $RUN_DIR"
fi
