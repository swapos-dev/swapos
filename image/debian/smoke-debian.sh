#!/usr/bin/env bash
# Minimal boot smoke for the Debian image spike. TEMPORARY: replaced by the shared
# image/smoke/smoke.sh (SWAPOS-29) once that lands on main.
#   smoke-debian.sh <image.qcow2> [serial-log]
# Boots under QEMU (UEFI/OVMF, KVM if available) with a blank data disk, waits for
# swaposd's "starting" line on the serial console, checks that root is read-only, powers off.
set -euo pipefail

img=${1:?usage: smoke-debian.sh <image.qcow2> [serial-log]}
log=${2:-serial.log}
timeout_s=${SMOKE_TIMEOUT:-300}

ovmf=""
for f in /usr/share/OVMF/OVMF_CODE_4M.fd /usr/share/OVMF/OVMF_CODE.fd /usr/share/qemu/OVMF.fd; do
  [ -f "$f" ] && { ovmf=$f; break; }
done
[ -n "$ovmf" ] || { echo "OVMF firmware not found (apt install ovmf)" >&2; exit 1; }

work=$(mktemp -d)
qpid=""
cleanup() {
  [ -n "$qpid" ] && kill "$qpid" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

qemu-img create -q -f qcow2 "$work/data.qcow2" 1G
# Work on a copy so the artifact stays pristine.
qemu-img create -q -f qcow2 -b "$(realpath "$img")" -F qcow2 "$work/root.qcow2"
cp "$ovmf" "$work/code.fd"

accel=tcg
cpu=max
if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then accel=kvm; cpu=host; fi
echo "smoke: accel=$accel image=$img"

: >"$log"
qemu-system-x86_64 -machine "q35,accel=$accel" -cpu "$cpu" -m 2048 -smp 2 \
  -drive "if=pflash,format=raw,readonly=on,file=$work/code.fd" \
  -drive "file=$work/root.qcow2,if=virtio,format=qcow2" \
  -drive "file=$work/data.qcow2,if=virtio,format=qcow2" \
  -netdev user,id=n0 -device virtio-net-pci,netdev=n0 \
  -display none -serial "file:$log" -monitor none -no-reboot &
qpid=$!

# On failure, give the image's swapos-boot-report unit time to print its diagnostics
# (failed units + their journal) to the serial console, then show the tail of the log.
fail() {
  echo "SMOKE FAIL: $1" >&2
  w=$((SECONDS + 60))
  while kill -0 "$qpid" 2>/dev/null && ! grep -q 'BOOT-REPORT END' "$log" && [ $SECONDS -lt $w ]; do sleep 2; done
  grep 'BOOT-REPORT' "$log" >&2 || true
  tail -n 60 "$log" >&2 || true
  exit 1
}

# 1. swaposd up. Its "starting" line is echoed to the console by swaposd.service.
deadline=$((SECONDS + timeout_s))
until grep -q '"msg":"starting"' "$log"; do
  kill -0 "$qpid" 2>/dev/null || fail "qemu exited before swaposd started"
  [ $SECONDS -lt $deadline ] || fail "timeout (${timeout_s}s) waiting for swaposd starting line"
  sleep 2
done
echo "smoke: swaposd started after ~$((SECONDS - (deadline - timeout_s)))s"

# 2. Read-only root. No guest agent yet, so the image prints its mount state: we boot
#    with `ro` on the kernel command line. The kernel's "Command line:" message is hidden by "quiet", so the image's
#    swapos-boot-report unit prints /proc/cmdline and the live root mount options.
until grep -q 'BOOT-REPORT END' "$log"; do
  kill -0 "$qpid" 2>/dev/null || fail "qemu exited before the boot report"
  [ $SECONDS -lt $((deadline + 60)) ] || fail "timeout waiting for BOOT-REPORT"
  sleep 2
done
grep -Eq 'BOOT-REPORT cmdline=.*(^| )ro( |$)' "$log" || fail "kernel command line does not contain ro"
grep -Eq 'BOOT-REPORT root-options=(ro|.*,ro)(,|$)' "$log" || fail "root is not mounted read-only"
echo "smoke: root is read-only (cmdline and mount options)"
# Units that fail on a read-only root are a smoke failure too.
grep -q 'BOOT-REPORT failed-count=0' "$log" || fail "systemd reports failed units"

# 3. Always power off (trap kills qemu; this makes it explicit).
kill "$qpid" 2>/dev/null || true
wait "$qpid" 2>/dev/null || true
qpid=""
echo "SMOKE OK"
