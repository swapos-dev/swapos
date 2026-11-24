#!/usr/bin/env bash
# Build static swaposd and swapos into dev/.run/bin/.
# Uses a Go toolchain on PATH if it is new enough, else the official golang image via Docker.
set -euo pipefail
set +x
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

want="$(gomod_go_version)"
[ -n "$want" ] || die "cannot read the go version from go.mod"
case "$want" in
  *.*.*) want_mm="${want%.*}" ;; # 1.26.0 -> 1.26
  *) want_mm="$want" ;;
esac

mkdir -p "$BIN_DIR" "$RUN_DIR/cache/go-build" "$RUN_DIR/cache/go-mod"
chmod 0700 "$RUN_DIR"

version="$(git -C "$REPO_DIR" describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)"
commit="$(git -C "$REPO_DIR" rev-parse --short HEAD 2>/dev/null || echo unknown)"
ldflags="-s -w -X github.com/swapos-dev/swapos/internal/version.Version=$version -X github.com/swapos-dev/swapos/internal/version.Commit=$commit"

have=""
have_go=0
if command -v go >/dev/null 2>&1; then
  have="$(GOTOOLCHAIN=local go env GOVERSION 2>/dev/null | sed 's/^go//' || true)"
  if [ -n "$have" ] && [ "$(printf '%s\n%s\n' "$want" "$have" | sort -V | head -n1)" = "$want" ]; then
    have_go=1
  fi
fi

if [ "$have_go" = 1 ]; then
  info "building with local Go $have (go.mod wants >= $want)"
  (
    cd "$REPO_DIR"
    GOTOOLCHAIN=local CGO_ENABLED=0 \
      go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$BIN_DIR/" ./cmd/swaposd ./cmd/swapos
  )
elif command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  info "no usable local Go (need >= $want); building with docker image golang:$want_mm"
  docker run --rm \
    --user "$(id -u):$(id -g)" \
    -v "$REPO_DIR:/src:ro" \
    -v "$RUN_DIR:/out" \
    -w /src \
    -e CGO_ENABLED=0 -e GOTOOLCHAIN=local \
    -e HOME=/tmp \
    -e GOCACHE=/out/cache/go-build -e GOMODCACHE=/out/cache/go-mod \
    "golang:$want_mm" \
    go build -trimpath -buildvcs=false -ldflags "$ldflags" -o /out/bin/ ./cmd/swaposd ./cmd/swapos
else
  die "need a Go toolchain >= $want on PATH, or a working Docker (docker info must succeed)"
fi

[ -x "$BIN_DIR/swaposd" ] && [ -x "$BIN_DIR/swapos" ] || die "build finished but binaries are missing"
info "built: $BIN_DIR/swaposd and $BIN_DIR/swapos"
