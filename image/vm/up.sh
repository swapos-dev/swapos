#!/usr/bin/env bash
# Boot a swapos-alpine qcow2 under QEMU (KVM if available) on a TEST host.
#
# Usage: image/vm/up.sh [image.qcow2]    (default: images/LATEST from fetch.sh)
# Env:   SWAPOS_VM_DIR          work dir (default ~/.cache/swapos-vm)
#        SWAPOS_VM_MIN_FREE_GB  refuse to start below this much free space (5)
#        SWAPOS_VM_DATA_MB      data disk size (1024)
#        SWAPOS_VM_MEM          guest RAM in MiB (2048)
#        SWAPOS_VM_CPUS         guest vCPUs (2)
#        SWAPOS_VM_SSH_PORT     host port on 127.0.0.1 forwarded to guest 22 (2222)
#        SWAPOS_VM_TIMEOUT      seconds to wait for swaposd (180)
#        SWAPOS_VM_SEED         NoCloud seed image (label cidata) for SSH access (none)
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

MIN_FREE_GB="${SWAPOS_VM_MIN_FREE_GB:-5}"
DATA_MB="${SWAPOS_VM_DATA_MB:-1024}"
MEM="${SWAPOS_VM_MEM:-2048}"
CPUS="${SWAPOS_VM_CPUS:-2}"
SSH_PORT="${SWAPOS_VM_SSH_PORT:-2222}"
TIMEOUT="${SWAPOS_VM_TIMEOUT:-180}"
need_uint SWAPOS_VM_MIN_FREE_GB "$MIN_FREE_GB"
need_uint SWAPOS_VM_DATA_MB "$DATA_MB"
need_uint SWAPOS_VM_MEM "$MEM"
need_uint SWAPOS_VM_CPUS "$CPUS"
need_uint SWAPOS_VM_SSH_PORT "$SSH_PORT"
need_uint SWAPOS_VM_TIMEOUT "$TIMEOUT"

# --- disk guard -------------------------------------------------------------
mkdir -p "$VM_DIR"
free_kb="$(df -Pk "$VM_DIR" | awk 'NR==2 {print $4}')"
free_gb=$((free_kb / 1024 / 1024))
echo "vm: free space under $VM_DIR: ${free_gb} GB (minimum ${MIN_FREE_GB} GB)"
if [ "$free_gb" -lt "$MIN_FREE_GB" ]; then
  die "not enough free disk space (${free_gb} GB < ${MIN_FREE_GB} GB); free some or lower SWAPOS_VM_MIN_FREE_GB"
fi

# --- image ------------------------------------------------------------------
IMG="${1:-}"
if [ -z "$IMG" ]; then
  [ -f "$VM_DIR/images/LATEST" ] || die "no image given and none fetched; run image/vm/fetch.sh"
  IMG="$VM_DIR/images/$(cat "$VM_DIR/images/LATEST")"
fi
[ -f "$IMG" ] || die "image not found: $IMG"
IMG="$(readlink -f "$IMG")"

# --- refuse if a previous VM is still around --------------------------------
RUN="$VM_DIR/run"
if container_exists; then
  die "container $VM_CONTAINER exists; run image/vm/down.sh first"
fi
if [ -f "$RUN/qemu.pid" ] && kill -0 "$(cat "$RUN/qemu.pid")" 2>/dev/null; then
  die "a VM is still running (pid $(cat "$RUN/qemu.pid")); run image/vm/down.sh first"
fi
rm -rf "$RUN"
mkdir -p "$RUN"

# Host-side qemu, or the container fallback.
USE_CONTAINER=0
have qemu-system-x86_64 || USE_CONTAINER=1

# A container sees the base image at the same path.
VM_EXTRA_MOUNT=""
case "$IMG" in
  "$VM_DIR"/*) ;;
  *) VM_EXTRA_MOUNT="$(dirname "$IMG")" ;;
esac
export VM_EXTRA_MOUNT

# --- disks ------------------------------------------------------------------
# The seed is copied into run/, so the container sees it too.
SEED="${SWAPOS_VM_SEED:-}"
if [ -n "$SEED" ]; then
  [ -f "$SEED" ] || die "seed image not found: $SEED"
  cp "$SEED" "$RUN/seed.img"
fi
# The overlay gets the base image's virtual size explicitly (no resize), so the
# guest cannot write more than that into it: it grows to at most about that size.
vsize="$(run_tool qemu-img info "$IMG" | sed -n 's/^virtual size:.*(\([0-9]*\) bytes).*/\1/p')"
need_uint "virtual size of $IMG" "$vsize"
run_tool qemu-img create -q -f qcow2 -F qcow2 -b "$IMG" "$RUN/root.qcow2" "$vsize"
truncate -s "${DATA_MB}M" "$RUN/data.raw"
# The image expects LABEL=swapos-data (a blank volume is not formatted by the image yet).
run_tool mkfs.ext4 -q -F -L swapos-data "$RUN/data.raw"

# --- accel ------------------------------------------------------------------
ACCEL=(-machine accel=tcg -cpu max)
KVM=0
if [ -e /dev/kvm ] && [ -w /dev/kvm ]; then
  ACCEL=(-enable-kvm -cpu host)
  KVM=1
else
  echo "vm: WARNING: /dev/kvm not usable, falling back to TCG (slow; consider a larger SWAPOS_VM_TIMEOUT)" >&2
fi

LOG="$RUN/serial.log"
: > "$LOG"

QARGS=("${ACCEL[@]}" -m "$MEM" -smp "$CPUS"
  -display none
  -serial "file:$LOG"
  -monitor "unix:$RUN/monitor.sock,server,nowait"
  -drive "file=$RUN/root.qcow2,if=virtio,format=qcow2"
  -drive "file=$RUN/data.raw,if=virtio,format=raw"
  -device virtio-net-pci,netdev=n0
  -no-reboot)
if [ -n "$SEED" ]; then
  QARGS+=(-drive "file=$RUN/seed.img,if=virtio,format=raw,readonly=on")
fi

if [ "$USE_CONTAINER" -eq 0 ]; then
  MODE="native qemu"
  qemu-system-x86_64 "${QARGS[@]}" \
    -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$SSH_PORT-:22" \
    -daemonize -pidfile "$RUN/qemu.pid"
else
  MODE="container $VM_QEMU_IMAGE"
  ensure_qemu_image
  dargs=(-d --name "$VM_CONTAINER" --user "$(id -u):$(id -g)"
    -v "$VM_DIR:$VM_DIR"
    -p "127.0.0.1:$SSH_PORT:$SSH_PORT")
  if [ -n "$VM_EXTRA_MOUNT" ]; then
    dargs+=(-v "$VM_EXTRA_MOUNT:$VM_EXTRA_MOUNT:ro")
  fi
  if [ "$KVM" -eq 1 ]; then
    dargs+=(--device /dev/kvm --group-add "$(stat -c %g /dev/kvm)")
  fi
  docker run "${dargs[@]}" --entrypoint qemu-system-x86_64 "$VM_QEMU_IMAGE" \
    "${QARGS[@]}" -netdev "user,id=n0,hostfwd=tcp::$SSH_PORT-:22" >/dev/null
fi
echo "vm: started ($MODE, accel=${ACCEL[*]}), waiting up to ${TIMEOUT}s for swaposd"

alive() {
  if [ "$USE_CONTAINER" -eq 1 ]; then
    container_running
  else
    [ -f "$RUN/qemu.pid" ] && kill -0 "$(cat "$RUN/qemu.pid")" 2>/dev/null
  fi
}

deadline=$((SECONDS + TIMEOUT))
found=0
while [ "$SECONDS" -lt "$deadline" ]; do
  alive || { echo "vm: qemu exited early" >&2; break; }
  if grep -q '"msg":"starting"' "$LOG"; then found=1; break; fi
  sleep 2
done
sleep 2

if [ "$found" -ne 1 ]; then
  echo "----- serial log (tail) -----" >&2
  tail -n 40 "$LOG" >&2 || true
  echo "vm: FAIL - no swaposd 'starting' line within ${TIMEOUT}s; VM left up for inspection, stop it with image/vm/down.sh" >&2
  exit 2
fi

rootopts="$(grep -o 'swapos-boot: rootopts=[^[:space:]]*' "$LOG" | tail -n1 | cut -d= -f2 || true)"
echo "vm: boot ok, swaposd started"
echo "vm: rootopts: ${rootopts:-<not seen>}"
echo "vm: serial log: tail -f $LOG"
if [ -n "$SEED" ]; then
  echo "vm: ssh (127.0.0.1:$SSH_PORT only): ssh -p $SSH_PORT alpine@127.0.0.1"
else
  echo "vm: no SSH login without user-data; set SWAPOS_VM_SEED (see image/vm/README.md)"
fi
echo "vm: stop with image/vm/down.sh"
