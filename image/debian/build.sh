#!/usr/bin/env bash
# Build the swapos-debian image with one tool and print a machine-greppable result line.
#   image/debian/build.sh <mkosi|debos>
# Env: SWAPOSD_BIN (default <repo>/bin/swaposd, built by `make build`),
#      OUT_DIR (default image/debian/out), MKOSI (mkosi command), DEBOS (debos command).
# Output: $OUT_DIR/swapos-debian-<tool>.{qcow2,raw}
#   RESULT tool=<t> seconds=<n> qcow2_bytes=<n> raw_bytes=<n> raw_sha256=<hex>
# Run as a normal user with sudo available only if your mkosi/debos setup needs it; this
# script never calls sudo itself. Do NOT run on a host with little free disk: the build
# needs ~15 GB. It is meant for CI (see .github/workflows/image-debian-spike.yml).
set -euo pipefail

tool=${1:?usage: build.sh <mkosi|debos>}
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
# shellcheck source=versions.env
. "$here/versions.env"
out=${OUT_DIR:-$here/out}
swaposd=${SWAPOSD_BIN:-$repo/bin/swaposd}

[ -x "$swaposd" ] || { echo "missing $swaposd (run make build)" >&2; exit 1; }
mkdir -p "$out"
out=$(cd "$out" && pwd)

# Deterministic timestamps derived from the pinned snapshot (YYYYMMDDTHHMMSSZ).
ts=$DEBIAN_SNAPSHOT
SOURCE_DATE_EPOCH=$(date -u -d "${ts:0:4}-${ts:4:2}-${ts:6:2}T${ts:9:2}:${ts:11:2}:${ts:13:2}Z" +%s)
export SOURCE_DATE_EPOCH

# stage_overlay <dir>: common rootfs + swaposd binary.
stage_overlay() {
  rm -rf "$1"
  mkdir -p "$1"
  cp -a "$here/common/rootfs/." "$1/"
  install -D -m 0755 "$swaposd" "$1/usr/sbin/swaposd"
  # Exec bits are enforced here so the recipe does not depend on git file modes.
  chmod 0755 "$1/usr/libexec/swapos/data-init.sh" "$1/usr/libexec/swapos/boot-report.sh" "$1/usr/libexec/swapos-build/finalize.sh"
}
chmod 0755 "$here/mkosi/mkosi.postinst.chroot"

start=$SECONDS
case $tool in
  mkosi)
    stage=$here/.stage/mkosi
    rm -rf "$stage"
    stage_overlay "$stage/rootfs"
    bash "$here/common/nvidia-toolkit-repo.sh" "$stage/pkgmngr"
    ${MKOSI:-mkosi} --directory "$here/mkosi" --force \
      --mirror "https://snapshot.debian.org/archive/debian/$DEBIAN_SNAPSHOT" \
      --extra-tree "$stage/rootfs" \
      --package-manager-tree "$stage/pkgmngr" \
      --output-directory "$stage/out" \
      build
    raw_src=$stage/out/swapos-debian-mkosi.raw
    ;;
  debos)
    # fakemachine only mounts the recipe directory, so the overlay is staged inside it.
    stage=$here/debos/.stage
    rm -rf "$stage"
    stage_overlay "$stage/overlay"
    mv "$stage/overlay/etc/fstab" "$stage/overlay/etc/fstab.swapos"
    bash "$here/common/nvidia-toolkit-repo.sh" "$stage/overlay"
    mkdir -p "$stage/out"
    # fakemachine's default memory is too small for the NVIDIA + containerd unpack.
    ${DEBOS:-debos} --memory "${DEBOS_MEMORY:-6G}" \
      -t "snapshot:$DEBIAN_SNAPSHOT" -t "release:$DEBIAN_RELEASE" \
      -t "overlay:.stage/overlay" -t "image:swapos-debian-debos.raw" \
      --artifactdir "$stage/out" \
      "$here/debos/swapos-debian.yaml"
    raw_src=$stage/out/swapos-debian-debos.raw
    ;;
  *) echo "unknown tool: $tool" >&2; exit 2 ;;
esac

[ -f "$raw_src" ] || { echo "build produced no raw image at $raw_src" >&2; exit 1; }
cp --sparse=always "$raw_src" "$out/swapos-debian-$tool.raw"
qemu-img convert -f raw -O qcow2 -c "$out/swapos-debian-$tool.raw" "$out/swapos-debian-$tool.qcow2"
rm -rf "$stage/out"

elapsed=$((SECONDS - start))
sha=$(sha256sum "$out/swapos-debian-$tool.raw" | cut -d' ' -f1)
echo "RESULT tool=$tool seconds=$elapsed qcow2_bytes=$(stat -c %s "$out/swapos-debian-$tool.qcow2") raw_bytes=$(stat -c %s "$out/swapos-debian-$tool.raw") raw_sha256=$sha"
