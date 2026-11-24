#!/usr/bin/env bash
# Make a FRESH Claude login for the harness and install it into the credential store.
# Usage: dev/login.sh <account>      (account name as in dev/.run/etc/accounts.yaml)
#
# The token files are only moved with cp/chmod. This script never prints, logs or
# copies their content anywhere else.
set -euo pipefail
set +x
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

[ "$#" -eq 1 ] || die "usage: dev/login.sh <account>"
account="$1"
[[ "$account" =~ ^[a-z0-9][a-z0-9_-]{0,31}$ ]] || die "invalid account name (allowed: ^[a-z0-9][a-z0-9_-]{0,31}\$)"
[ "$(id -u)" -ne 0 ] || die "run this as an ordinary user, not root"
command -v claude >/dev/null 2>&1 || die "Claude Code CLI ('claude') is not on PATH"

umask 077
mkdir -p "$RUN_DIR" "$CREDS_DIR"
chmod 0700 "$RUN_DIR" "$CREDS_DIR"

dest="$CREDS_DIR/$account"
if [ -e "$dest/.credentials.json" ]; then
  die "$dest already holds a login. Remove it first if you really want a new one (and stop swaposd): rm -r -- '$dest'"
fi

tmp="$(mktemp -d "${TMPDIR:-/tmp}/swapos-login.XXXXXX")"
chmod 0700 "$tmp"
cleanup() {
  rm -rf -- "$tmp"
}
trap cleanup EXIT

info "Starting Claude Code with an empty config dir."
info "Run /login, sign in with the account meant for this harness, then /exit."
info "This must be a fresh login. Do not use a login that another machine or tool shares."
CLAUDE_CONFIG_DIR="$tmp" claude || info "claude exited with a non-zero status; checking for a login anyway"

[ -f "$tmp/.credentials.json" ] && [ ! -L "$tmp/.credentials.json" ] ||
  die "no .credentials.json was written (did /login finish?). Nothing was installed."

mkdir -p "$dest"
chmod 0700 "$dest"
cp -- "$tmp/.credentials.json" "$dest/.credentials.json"
chmod 0600 "$dest/.credentials.json"
if [ -f "$tmp/.claude.json" ] && [ ! -L "$tmp/.claude.json" ]; then
  cp -- "$tmp/.claude.json" "$dest/.claude.json"
  chmod 0600 "$dest/.claude.json"
fi

info "Installed the login for '$account' into $dest (files mode 0600)."
info "Next: make sure '$account' is listed in $ETC_DIR/accounts.yaml, then start or restart"
info "swaposd (dev/up.sh). A login stored while swaposd runs is picked up for new jobs;"
info "a restart is the simple way to make sure."
