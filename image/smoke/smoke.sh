#!/usr/bin/env bash
# Boot a SwapOS image in QEMU and check it came up. Shared by all image variants
# (ADR-0008 rule 5): it only relies on the serial console, not on the init system.
#
# Usage: image/smoke/smoke.sh <image.qcow2>
# Env:   SMOKE_TIMEOUT  seconds to wait for swaposd (default 180)
#        SMOKE_LOG      serial log path (default out/smoke-serial.log)
#        SMOKE_MEM      guest RAM in MiB (default 1024)
# Exit:  0 pass, 1 assertion failed, 2 timeout / usage error.
set -euo pipefail

IMG="${1:?usage: smoke.sh <image.qcow2>}"
TIMEOUT="${SMOKE_TIMEOUT:-180}"
LOG="${SMOKE_LOG:-out/smoke-serial.log}"
MEM="${SMOKE_MEM:-1024}"
# Fixed uid of the job user, set in image/alpine/configure.sh (JOB_UID).
JOB_UID="${SMOKE_JOB_UID:-900}"

[ -f "$IMG" ] || { echo "smoke: image not found: $IMG" >&2; exit 2; }
mkdir -p "$(dirname "$LOG")"
: > "$LOG"

WORK="$(mktemp -d)"
QPID=""
cleanup() {
  if [ -n "$QPID" ] && kill -0 "$QPID" 2>/dev/null; then
    kill "$QPID" 2>/dev/null || true
    sleep 1
    kill -9 "$QPID" 2>/dev/null || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

# Throw-away overlay so the tested image stays untouched.
IMG_ABS="$(readlink -f "$IMG")"
qemu-img create -q -f qcow2 -F qcow2 -b "$IMG_ABS" "$WORK/root.qcow2"
# Data disk: the image expects LABEL=swapos-data. Provisioning of a blank volume
# belongs to the first-boot wizard (not built yet), so label it here.
truncate -s 256M "$WORK/data.raw"
mkfs.ext4 -q -F -L swapos-data "$WORK/data.raw"

ACCEL=(-machine accel=tcg -cpu max)
if [ -e /dev/kvm ] && [ -w /dev/kvm ]; then
  ACCEL=(-enable-kvm -cpu host)
fi
echo "smoke: accel=${ACCEL[*]}"

qemu-system-x86_64 \
  "${ACCEL[@]}" -m "$MEM" -smp 2 \
  -display none -monitor none -serial "file:$LOG" \
  -drive "file=$WORK/root.qcow2,if=virtio,format=qcow2" \
  -drive "file=$WORK/data.raw,if=virtio,format=raw" \
  -netdev user,id=n0 -device virtio-net-pci,netdev=n0 \
  -no-reboot &
QPID=$!

deadline=$((SECONDS + TIMEOUT))
found=0
while [ "$SECONDS" -lt "$deadline" ]; do
  if ! kill -0 "$QPID" 2>/dev/null; then
    echo "smoke: qemu exited early" >&2
    break
  fi
  if grep -q '"msg":"starting"' "$LOG"; then found=1; break; fi
  sleep 2
done

# Give the boot-info lines a moment to flush, then show what we got.
sleep 2
echo "----- serial log (tail) -----"
tail -n 60 "$LOG" || true
echo "-----------------------------"

if [ "$found" -ne 1 ]; then
  echo "smoke: FAIL - no swaposd 'starting' log line within ${TIMEOUT}s" >&2
  exit 2
fi
echo "smoke: ok - swaposd started"

fail=0
rootopts="$(grep -o 'swapos-boot: rootopts=[^[:space:]]*' "$LOG" | tail -n1 | cut -d= -f2 || true)"
case ",$rootopts," in
  *,ro,*) echo "smoke: ok - root is read-only ($rootopts)" ;;
  *) echo "smoke: FAIL - root not read-only (opts='${rootopts:-missing}')" >&2; fail=1 ;;
esac
if grep -q 'swapos-boot: data=/dev/' "$LOG"; then
  echo "smoke: ok - data volume mounted at /var/lib/swapos"
else
  echo "smoke: FAIL - data volume not mounted" >&2; fail=1
fi
if grep -qE 'swapos-boot: cgroup=cgroup2(fs)?([[:space:]]|$)' "$LOG"; then
  echo "smoke: ok - cgroup v2 unified hierarchy"
else
  echo "smoke: FAIL - cgroup v2 not mounted at /sys/fs/cgroup" >&2; fail=1
fi

# swaposd's start_pre creates /sys/fs/cgroup/swapos and delegates controllers; the
# bootinfo line is printed after swaposd started, so give it a moment.
for _ in 1 2 3 4 5 6 7 8 9 10; do
  grep -q 'swapos-boot: swapos-cgroup=' "$LOG" && break
  sleep 2
done
swcg="$(grep -o 'swapos-boot: swapos-cgroup=[^[:cntrl:]]*' "$LOG" | tail -n1 | cut -d= -f2- || true)"
case "$swcg" in
  "ok controllers="*)
    echo "smoke: ok - swapos cgroup ($swcg)"
    for c in memory pids; do
      # the guest kernel offers memory and pids; a missing one means delegation failed
      case ",${swcg#ok controllers=}," in
        *",$c,"*) ;;
        *) echo "smoke: FAIL - controller $c not delegated to /sys/fs/cgroup/swapos ($swcg)" >&2; fail=1 ;;
      esac
    done ;;
  *) echo "smoke: FAIL - swapos cgroup line is '${swcg:-missing}', want 'ok controllers=...'" >&2; fail=1 ;;
esac

# Managed settings (ADR-0010): the hooks cannot be switched off by a job only if
# the file is root-owned and not writable by anyone else.
ms="$(grep -o 'swapos-boot: managed-settings=[^\r]*' "$LOG" | tail -n1 | cut -d= -f2- | tr -d '\r' || true)"
msdir="$(grep -o 'swapos-boot: managed-settings-dir=[^\r]*' "$LOG" | tail -n1 | cut -d= -f2- | tr -d '\r' || true)"
if [ "$ms" = "644 0:0" ]; then
  echo "smoke: ok - /etc/claude-code/managed-settings.json is 0644 root:root"
else
  echo "smoke: FAIL - managed-settings.json is '${ms:-missing}', want '644 0:0'" >&2; fail=1
fi
if [ "$msdir" = "755 0:0" ]; then
  echo "smoke: ok - /etc/claude-code is 0755 root:root"
else
  echo "smoke: FAIL - /etc/claude-code is '${msdir:-missing}', want '755 0:0'" >&2; fail=1
fi
# swaposd checks the file at start and refuses to run on a bad one.
if grep -q 'managed settings ' "$LOG"; then
  echo "smoke: FAIL - swaposd rejected the managed settings file:" >&2
  grep 'managed settings ' "$LOG" | tail -n3 >&2; fail=1
else
  echo "smoke: ok - swaposd accepted the managed settings file"
fi

# Job isolation (ADR-0014). With job_user set swaposd refuses to start unless the user,
# /etc/swapos/job-uids and fs.protected_hardlinks=1 are in place, so it must log "serving".
for _ in 1 2 3 4 5 6 7 8 9 10; do
  grep -q '"msg":"serving"' "$LOG" && break
  sleep 2
done
if grep -q '"msg":"serving"' "$LOG"; then
  echo "smoke: ok - swaposd is serving (it did not refuse to start with job_user)"
else
  echo "smoke: FAIL - swaposd did not log 'serving'; it may have refused to start:" >&2
  grep -E '"level":"(ERROR|error)"|job_user|job-uids|protected_hardlinks' "$LOG" | tail -n5 >&2 || true
  fail=1
fi
jline="$(grep -o 'swapos-boot: job-user=[^[:cntrl:]]*' "$LOG" | tail -n1 | tr -d '\r' || true)"
case "$jline" in
  "swapos-boot: job-user=$JOB_UID "*) echo "smoke: ok - job user is uid $JOB_UID" ;;
  *) echo "smoke: FAIL - job user line is '${jline:-missing}', want job-user=$JOB_UID" >&2; fail=1 ;;
esac
case "$jline" in
  *" protected_hardlinks=1 "*|*" protected_hardlinks=1") echo "smoke: ok - fs.protected_hardlinks=1" ;;
  *) echo "smoke: FAIL - protected_hardlinks is not 1 ('${jline:-missing}')" >&2; fail=1 ;;
esac
case "$jline" in
  *"ptrace_scope=none"*) echo "smoke: warn - kernel has no Yama (ptrace_scope=none)" ;;
esac
jsock="$(grep -o 'swapos-boot: job-socket=[^[:cntrl:]]*' "$LOG" | tail -n1 | cut -d= -f2- | tr -d '\r' || true)"
if [ -z "$jsock" ] || [ "$jsock" = missing ]; then
  # The job socket arrives with a later daemon change; not a failure yet.
  echo "smoke: warn - job socket /run/swapos/job/job.sock missing"
else
  echo "smoke: ok - job socket ($jsock)"
fi

# OpenRC prints "* Starting sshd ... [ ok ]" (Debian/systemd prints its own form;
# the Debian variant will add its pattern when it moves to this shared script).
if grep -qE 'Starting sshd .*\[ ok \]|Started (ssh|sshd)\.service' "$LOG"; then
  echo "smoke: ok - sshd started"
else
  echo "smoke: FAIL - sshd did not start" >&2; fail=1
fi

# TODO(job API): start a job, kill it, assert state via the swaposd API.
# TODO(reconciliation): reboot the VM with a running job, assert it is reconciled.
# Both need a job API in swaposd (ADR-0006) and a way to reach it from the host.

exit "$fail"
