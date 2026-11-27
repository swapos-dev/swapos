#!/usr/bin/env bash
# Build the swapos-debian image with mkosi and print a machine-greppable result line.
#   image/debian/build.sh mkosi
# Env: SWAPOSD_BIN, SWAPOS_BIN (default <repo>/bin/{swaposd,swapos}, built by `make build`),
#      OUT_DIR (default image/debian/out), MKOSI (mkosi command).
# Output: $OUT_DIR/swapos-debian-mkosi.{qcow2,raw}
#   RESULT tool=mkosi seconds=<n> qcow2_bytes=<n> raw_bytes=<n> raw_sha256=<hex>
# Run as a normal user; this script never calls sudo itself. Do NOT run on a host with
# little free disk: the build needs ~15 GB. It is meant for CI
# (see .github/workflows/image-debian-spike.yml).
set -euo pipefail

tool=${1:?usage: build.sh mkosi}
[ "$tool" = mkosi ] || { echo "unknown tool: $tool (only mkosi is supported)" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
# shellcheck source=versions.env
. "$here/versions.env"
out=${OUT_DIR:-$here/out}
swaposd=${SWAPOSD_BIN:-$repo/bin/swaposd}
swapos=${SWAPOS_BIN:-$repo/bin/swapos}

[ -x "$swaposd" ] || { echo "missing $swaposd (run make build)" >&2; exit 1; }
[ -x "$swapos" ] || { echo "missing $swapos (run make build)" >&2; exit 1; }
mkdir -p "$out"
out=$(cd "$out" && pwd)

# Deterministic timestamps derived from the pinned snapshot (YYYYMMDDTHHMMSSZ).
# Passed to mkosi as --source-date-epoch; mkosi.conf pins the partition/filesystem Seed=.
ts=$DEBIAN_SNAPSHOT
SOURCE_DATE_EPOCH=$(date -u -d "${ts:0:4}-${ts:4:2}-${ts:6:2}T${ts:9:2}:${ts:11:2}:${ts:13:2}Z" +%s)
export SOURCE_DATE_EPOCH

# stage_overlay <dir>: common rootfs + swaposd binary.
stage_overlay() {
  rm -rf "$1"
  mkdir -p "$1"
  cp -a "$here/common/rootfs/." "$1/"
  install -D -m 0755 "$swaposd" "$1/usr/sbin/swaposd"
  # swaposd refuses to start without the CLI its hooks call.
  install -D -m 0755 "$swapos" "$1/usr/bin/swapos"
  # Exec bits are enforced here so the build does not depend on git file modes.
  chmod 0755 "$1/usr/libexec/swapos/data-init.sh" "$1/usr/libexec/swapos/boot-report.sh" "$1/usr/libexec/swapos-build/finalize.sh"
}
chmod 0755 "$here/mkosi/mkosi.postinst.chroot"

start=$SECONDS
stage=$here/.stage/mkosi
rm -rf "$stage"
stage_overlay "$stage/rootfs"
bash "$here/common/nvidia-toolkit-repo.sh" "$stage/pkgmngr"
${MKOSI:-mkosi} --directory "$here/mkosi" --force \
  --mirror "https://snapshot.debian.org/archive/debian/$DEBIAN_SNAPSHOT" \
  --source-date-epoch "$SOURCE_DATE_EPOCH" \
  --extra-tree "$stage/rootfs" \
  --package-manager-tree "$stage/pkgmngr" \
  --output-directory "$stage/out" \
  build
raw_src=$stage/out/swapos-debian-mkosi.raw

[ -f "$raw_src" ] || { echo "build produced no raw image at $raw_src" >&2; exit 1; }
cp --sparse=always "$raw_src" "$out/swapos-debian-mkosi.raw"
qemu-img convert -f raw -O qcow2 -c "$out/swapos-debian-mkosi.raw" "$out/swapos-debian-mkosi.qcow2"
rm -rf "$stage/out"

elapsed=$((SECONDS - start))
sha=$(sha256sum "$out/swapos-debian-mkosi.raw" | cut -d' ' -f1)
echo "RESULT tool=mkosi seconds=$elapsed qcow2_bytes=$(stat -c %s "$out/swapos-debian-mkosi.qcow2") raw_bytes=$(stat -c %s "$out/swapos-debian-mkosi.raw") raw_sha256=$sha"
