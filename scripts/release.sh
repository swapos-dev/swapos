#!/usr/bin/env bash
# Assemble the release assets. Called by .github/workflows/release.yml; see
# docs/releasing.md. Nothing here signs or publishes anything.
#
# Usage: scripts/release.sh check-version <version>
#        scripts/release.sh binaries <version> <dist-dir>
#        scripts/release.sh image    <version> <dist-dir>
#        scripts/release.sh checksums <version> <dist-dir>
#
# <version> is a semantic version with a leading "v", for example v1.2.3 or
# v1.2.3-rc.1. Build metadata ("+...") is not accepted.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ARCHES=(amd64 arm64)
# GitHub rejects release assets of 2 GiB or more.
MAX_ASSET_BYTES=$((2 * 1024 * 1024 * 1024))

die() { echo "release.sh: $*" >&2; exit 1; }

check_version() {
  local LC_ALL=C
  local num='(0|[1-9][0-9]*)'
  local pre='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
  local re="^v${num}\.${num}\.${num}(-${pre}(\.${pre})*)?\$"
  [[ $1 =~ $re ]] || die "not a release version (want vX.Y.Z or vX.Y.Z-pre): $(printf '%q' "$1")"
}

# The one list of asset names; "checksums" fails if the directory differs from it.
asset_names() {
  local version=$1 arch
  for arch in "${ARCHES[@]}"; do
    echo "swapos-${version}-linux-${arch}.tar.gz"
  done
  echo "swapos-${version}-alpine-amd64.qcow2"
  echo "swapos-${version}-alpine-amd64.raw.xz"
}

# Static binaries per architecture, packed with the license. The unpacked
# binaries stay in bin/release/linux_<arch>/ for the image build.
binaries() {
  local version=$1 dist=$2 arch stage commit epoch
  commit="$(git -C "$ROOT" rev-parse --short HEAD)"
  epoch="$(git -C "$ROOT" log -1 --format=%ct)"
  # Build every architecture before writing to <dist-dir>: bin/ is ignored by
  # git, and other new files would mark the later binaries as built from a
  # modified tree.
  for arch in "${ARCHES[@]}"; do
    stage="$ROOT/bin/release/linux_${arch}"
    mkdir -p "$stage"
    # The Makefile owns the build flags (CGO_ENABLED=0, -trimpath, ldflags).
    GOOS=linux GOARCH="$arch" make -C "$ROOT" build VERSION="$version" COMMIT="$commit"
    install -m 0755 "$ROOT/bin/swaposd" "$ROOT/bin/swapos" "$stage/"
    install -m 0644 "$ROOT/LICENSE" "$stage/LICENSE"
  done
  for arch in "${ARCHES[@]}"; do
    stage="$ROOT/bin/release/linux_${arch}"
    tar -C "$stage" --sort=name --owner=0 --group=0 --numeric-owner --mtime="@${epoch}" \
      -cf - LICENSE swapos swaposd |
      gzip -n -9 >"$dist/swapos-${version}-linux-${arch}.tar.gz"
  done
}

# Compress what image/alpine/build.sh wrote to out/. The qcow2 uses its built-in
# compression, so it boots without unpacking; the raw image is xz-compressed.
image() {
  local version=$1 dist=$2
  mkdir -p "$dist"
  qemu-img convert -c -f qcow2 -O qcow2 \
    "$ROOT/out/swapos-alpine.qcow2" "$dist/swapos-${version}-alpine-amd64.qcow2"
  xz -T0 -c "$ROOT/out/swapos-alpine.raw" >"$dist/swapos-${version}-alpine-amd64.raw.xz"
}

# Check the asset set and sizes, write SHA256SUMS and verify it.
checksums() {
  local version=$1 dist=$2 want have name size
  cd "$dist"
  rm -f SHA256SUMS
  want="$(asset_names "$version" | LC_ALL=C sort)"
  have="$(find . -mindepth 1 -printf '%P\n' | LC_ALL=C sort)"
  [ "$want" = "$have" ] || die "unexpected content in ${dist}; want:
${want}
have:
${have}"
  while IFS= read -r name; do
    [ -f "$name" ] && [ -s "$name" ] || die "asset is empty or not a file: $name"
    size="$(stat -c %s "$name")"
    [ "$size" -lt "$MAX_ASSET_BYTES" ] || die "asset $name is $size bytes, over the 2 GiB limit"
    echo "release.sh: $name $size bytes"
  done <<<"$want"
  # shellcheck disable=SC2086 # the names are built from a validated version
  sha256sum -- $want >SHA256SUMS
  sha256sum --check --strict SHA256SUMS
}

cmd="${1:-}"
case "$cmd" in
  check-version)
    [ $# -eq 2 ] || die "usage: release.sh check-version <version>"
    check_version "$2"
    ;;
  binaries | image | checksums)
    [ $# -eq 3 ] || die "usage: release.sh $cmd <version> <dist-dir>"
    check_version "$2"
    mkdir -p "$3"
    "$cmd" "$2" "$(cd "$3" && pwd)"
    ;;
  *) die "usage: release.sh check-version|binaries|image|checksums ..." ;;
esac
