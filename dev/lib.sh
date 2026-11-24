# shellcheck shell=bash
# Variables are used by the scripts that source this file.
# shellcheck disable=SC2034
# Shared helpers for the dev harness scripts. Sourced, not executed.

DEV_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_DIR="$(dirname "$DEV_DIR")"
RUN_DIR="$DEV_DIR/.run"
BIN_DIR="$RUN_DIR/bin"
STATE_DIR="$RUN_DIR/state"
CREDS_DIR="$RUN_DIR/creds"
ACC_RUN_DIR="$RUN_DIR/run"
ETC_DIR="$RUN_DIR/etc"
SOCKET="$ACC_RUN_DIR/swaposd.sock"
PID_FILE="$RUN_DIR/swaposd.pid"
LOG_FILE="$RUN_DIR/swaposd.log"

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

info() {
  printf '%s\n' "$*"
}

# Version from the "go" line of go.mod, e.g. 1.26.0 (the patch part may be missing).
gomod_go_version() {
  awk '$1 == "go" { print $2; exit }' "$REPO_DIR/go.mod"
}

# Succeeds if the pid file names a live swaposd process started from this harness.
daemon_running() {
  [ -f "$PID_FILE" ] || return 1
  local pid exe
  pid="$(cat "$PID_FILE" 2>/dev/null || true)"
  case "$pid" in
    '' | *[!0-9]*) return 1 ;;
  esac
  kill -0 "$pid" 2>/dev/null || return 1
  # Guard against a recycled pid: the executable must be our swaposd binary.
  # After dev/build.sh replaced the binary, the kernel reports the old one as
  # "<path> (deleted)"; that is still our daemon.
  exe="$(readlink "/proc/$pid/exe" 2>/dev/null || true)"
  [ "$exe" = "$BIN_DIR/swaposd" ] || [ "$exe" = "$BIN_DIR/swaposd (deleted)" ]
}
