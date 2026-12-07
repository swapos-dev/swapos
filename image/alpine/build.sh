#!/usr/bin/env bash
# Build the swapos-alpine VM image (qcow2 + raw) with alpine-make-vm-image.
# Must run as root (it uses loop/nbd devices and chroot). Runs in CI only.
#
# Usage: image/alpine/build.sh [path/to/swaposd]   (default: bin/swaposd; swapos is taken from the same
#        directory, or from $SWAPOS_BIN)
# Output: out/swapos-alpine.qcow2, out/swapos-alpine.raw
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
SWAPOSD_BIN="${1:-$ROOT/bin/swaposd}"
# The hooks in the managed settings call `swapos` (ADR-0010); it is built next to swaposd.
SWAPOS_BIN="${SWAPOS_BIN:-$(dirname "$SWAPOSD_BIN")/swapos}"
OUT="${OUT:-$ROOT/out}"

# --- Pins -------------------------------------------------------------------
# alpine-make-vm-image, pinned by commit (tag v0.13.4) and by the sha256 of its
# script file: we never run an unpinned downloaded script as root.
AMVI_TAG="${AMVI_TAG:-ab659ff532b0e27684a08d11df116b9f7665081a}" # v0.13.4
AMVI_SHA256="${AMVI_SHA256:-c643b7f894e34575836c4835bd2ded6f27958ea5212c1295b4f82ccd0b670029}"
# Alpine release branch the image is built from.
ALPINE_BRANCH="${ALPINE_BRANCH:-v3.24}"
ALPINE_MIRROR="${ALPINE_MIRROR:-https://dl-cdn.alpinelinux.org/alpine}"
IMAGE_SIZE="${IMAGE_SIZE:-2G}"
# ----------------------------------------------------------------------------

[ "$(id -u)" -eq 0 ] || { echo "build.sh: must run as root" >&2; exit 1; }
[ -x "$SWAPOSD_BIN" ] || { echo "build.sh: swaposd binary not found: $SWAPOSD_BIN (run 'make build')" >&2; exit 1; }
[ -x "$SWAPOS_BIN" ] || { echo "build.sh: swapos binary not found: $SWAPOS_BIN (run 'make build')" >&2; exit 1; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

AMVI="$WORK/alpine-make-vm-image"
curl -fsSL -o "$AMVI" \
  "https://raw.githubusercontent.com/alpinelinux/alpine-make-vm-image/${AMVI_TAG}/alpine-make-vm-image"
actual="$(sha256sum "$AMVI" | cut -d' ' -f1)"
if [ -z "$AMVI_SHA256" ]; then
  echo "build.sh: AMVI_SHA256 is not set. alpine-make-vm-image ${AMVI_TAG} has sha256 ${actual}" >&2
  echo "build.sh: verify it against the upstream release, then pin it in this script." >&2
  exit 1
fi
if [ "$actual" != "$AMVI_SHA256" ]; then
  echo "build.sh: sha256 mismatch for alpine-make-vm-image ${AMVI_TAG}: got ${actual}" >&2
  exit 1
fi
chmod +x "$AMVI"

# With --script-chroot the script's directory is bind-mounted into the chroot
# (at /mnt), so stage everything the configure script needs next to it.
STAGE="$WORK/stage"
mkdir -p "$STAGE"
cp "$HERE/configure.sh" "$STAGE/configure.sh"
cp -r "$HERE/files" "$STAGE/files"
install -m 0755 "$SWAPOSD_BIN" "$STAGE/swaposd"
install -m 0755 "$SWAPOS_BIN" "$STAGE/swapos"
chmod +x "$STAGE/configure.sh"

cat > "$WORK/repositories" <<REPOS
${ALPINE_MIRROR}/${ALPINE_BRANCH}/main
${ALPINE_MIRROR}/${ALPINE_BRANCH}/community
REPOS

mkdir -p "$OUT"
rm -f "$OUT/swapos-alpine.qcow2" "$OUT/swapos-alpine.raw"

# Package choices are explained in image/README.md.
PACKAGES="openrc openssh tiny-cloud tiny-cloud-nocloud doas busybox-openrc setpriv docker tailscale e2fsprogs util-linux-misc blkid"

"$AMVI" \
  --branch "$ALPINE_BRANCH" \
  --mirror-uri "$ALPINE_MIRROR" \
  --repositories-file "$WORK/repositories" \
  --image-format qcow2 \
  --image-size "$IMAGE_SIZE" \
  --serial-console \
  --packages "$PACKAGES" \
  --script-chroot \
  "$OUT/swapos-alpine.qcow2" -- "$STAGE/configure.sh"

qemu-img convert -f qcow2 -O raw "$OUT/swapos-alpine.qcow2" "$OUT/swapos-alpine.raw"
ls -l "$OUT"
