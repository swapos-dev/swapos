#!/usr/bin/env bash
# Download a CI-built swapos-alpine qcow2 (artifact of the image-alpine workflow).
#
# Usage: image/vm/fetch.sh [run-id]
#   no run-id: newest successful run on main.
# Env:   SWAPOS_VM_DIR  work dir (default ~/.cache/swapos-vm)
#        SWAPOS_REPO    owner/name (default: repo of the current directory, via gh)
# Result: $SWAPOS_VM_DIR/images/swapos-alpine-<run>.qcow2 plus .run-id and .sha256,
#         and images/LATEST naming it. Artifacts expire after 3 days in CI.
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

have gh || die "gh (GitHub CLI) not found on PATH"
RUN="${1:-}"
REPO="${SWAPOS_REPO:-$(gh repo view --json nameWithOwner --jq .nameWithOwner)}"
[ -n "$REPO" ] || die "cannot determine repo; set SWAPOS_REPO=owner/name"

if [ -z "$RUN" ]; then
  RUN="$(gh run list -R "$REPO" --workflow image-alpine.yml --branch main --event workflow_dispatch \
    --status success --limit 1 --json databaseId --jq '.[0].databaseId')"
  { [ -n "$RUN" ] && [ "$RUN" != "null" ]; } || die "no successful image-alpine run on main in $REPO"
fi
need_uint "run id" "$RUN"

IMGDIR="$VM_DIR/images"
mkdir -p "$IMGDIR"
DEST="$IMGDIR/swapos-alpine-$RUN.qcow2"
TMP="$(mktemp -d "$IMGDIR/.dl.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

echo "vm: downloading swapos-alpine-qcow2 from run $RUN of $REPO"
gh run download "$RUN" -R "$REPO" -n swapos-alpine-qcow2 -D "$TMP"
[ -f "$TMP/swapos-alpine.qcow2" ] || die "artifact has no swapos-alpine.qcow2 (expired or wrong run?)"

mv "$TMP/swapos-alpine.qcow2" "$DEST"
SUM="$(sha256sum "$DEST" | cut -d' ' -f1)"
echo "$RUN" > "$DEST.run-id"
echo "$SUM  $(basename "$DEST")" > "$DEST.sha256"
basename "$DEST" > "$IMGDIR/LATEST"

echo "vm: image  $DEST"
echo "vm: run id $RUN"
echo "vm: sha256 $SUM"
