#!/usr/bin/env bash
# Start swaposd as the current (non-root) user, with all state below dev/.run.
set -euo pipefail
set +x
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

[ "$(id -u)" -ne 0 ] || die "run this as an ordinary user, not root"
[ -x "$BIN_DIR/swaposd" ] && [ -x "$BIN_DIR/swapos" ] || die "binaries missing: run dev/build.sh first"
if daemon_running; then
  die "swaposd is already running (pid $(cat "$PID_FILE")); use dev/down.sh to stop it"
fi

# These paths end up in the config and in a shell command (swapos_binary); keep them plain.
for p in "$RUN_DIR" "$BIN_DIR/swapos"; do
  case "$p" in
    *[!A-Za-z0-9_./+@:,-]*) die "path '$p' has characters swaposd's config does not allow; check the repo out under a plainer path" ;;
  esac
done
# sun_path limit of a unix socket is 108 bytes.
[ "${#SOCKET}" -le 100 ] || die "socket path is too long (${#SOCKET} bytes): $SOCKET; move the checkout to a shorter path"

umask 077
for d in "$RUN_DIR" "$STATE_DIR" "$CREDS_DIR" "$ACC_RUN_DIR" "$ETC_DIR"; do
  mkdir -p "$d"
  chmod 0700 "$d"
done

claude_bin="$(command -v claude || true)"
if [ -z "$claude_bin" ]; then
  info "warning: 'claude' is not on PATH; jobs cannot run until you install Claude Code"
  claude_bin="claude"
fi

# The generated config is rewritten on every start so the paths always match this checkout.
sed \
  -e "s|@STATE_DIR@|$STATE_DIR|" \
  -e "s|@SOCKET@|$SOCKET|" \
  -e "s|@ACCOUNTS_FILE@|$ETC_DIR/accounts.yaml|" \
  -e "s|@CREDS_DIR@|$CREDS_DIR|" \
  -e "s|@ACC_RUN_DIR@|$ACC_RUN_DIR|" \
  -e "s|@CLAUDE_BINARY@|$claude_bin|" \
  -e "s|@SWAPOS_BINARY@|$BIN_DIR/swapos|" \
  "$DEV_DIR/swaposd.example.yaml" >"$ETC_DIR/swaposd.yaml"
chmod 0600 "$ETC_DIR/swaposd.yaml"

if [ ! -e "$ETC_DIR/accounts.yaml" ]; then
  cp "$DEV_DIR/accounts.example.yaml" "$ETC_DIR/accounts.yaml"
  chmod 0600 "$ETC_DIR/accounts.yaml"
  info "created $ETC_DIR/accounts.yaml from the example"
fi

"$BIN_DIR/swaposd" --config "$ETC_DIR/swaposd.yaml" --check-config >/dev/null ||
  die "swaposd --check-config failed (message above)"

nohup "$BIN_DIR/swaposd" --config "$ETC_DIR/swaposd.yaml" >>"$LOG_FILE" 2>&1 &
pid=$!
echo "$pid" >"$PID_FILE"
chmod 0600 "$PID_FILE" "$LOG_FILE"

ready=0
for _ in $(seq 1 40); do
  if ! kill -0 "$pid" 2>/dev/null; then
    rm -f "$PID_FILE"
    info "swaposd exited at start; last log lines:"
    tail -n 20 "$LOG_FILE" >&2 || true
    die "swaposd did not start"
  fi
  if SWAPOS_SOCKET="$SOCKET" "$BIN_DIR/swapos" account ls >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ "$ready" != 1 ]; then
  info "last log lines:"
  tail -n 20 "$LOG_FILE" >&2 || true
  die "swaposd is running (pid $pid) but the socket did not answer within 20 s; see $LOG_FILE"
fi

info "swaposd is up (pid $pid). Log: $LOG_FILE"
info "Use the CLI with:"
info "  export SWAPOS_SOCKET=$SOCKET"
info "  export PATH=$BIN_DIR:\$PATH"
