#!/usr/bin/env bash
# Boot a SwapOS image in QEMU and check it came up. Shared by all image variants
# (ADR-0008 rule 5): it only relies on the serial console, NoCloud user-data, SSH
# and ACPI, not on the init system.
#
# Usage: image/smoke/smoke.sh <image.qcow2>
# Env:   SMOKE_TIMEOUT           seconds to wait for swaposd (180; 600 without KVM)
#        SMOKE_SSH_TIMEOUT       then seconds to wait for an SSH login (120; 600)
#        SMOKE_POWEROFF_TIMEOUT  seconds for the ACPI power-down (90; 300)
#        SMOKE_LOG               serial log path (default out/smoke-serial.log)
#        SMOKE_MEM               guest RAM in MiB (default 1024)
#        SMOKE_SSH_USER          user that tiny-cloud creates (default alpine)
# Needs: qemu-system-x86_64, qemu-img, mkfs.ext4, dumpe2fs, genisoimage (or
#        xorriso), ssh, ssh-keygen, socat.
# Exit:  0 pass, 1 assertion failed, 2 timeout / usage error.
set -euo pipefail

IMG="${1:?usage: smoke.sh <image.qcow2>}"
LOG="${SMOKE_LOG:-out/smoke-serial.log}"
MEM="${SMOKE_MEM:-1024}"
SSH_USER="${SMOKE_SSH_USER:-alpine}"
# Fixed uid of the job user, set in image/alpine/configure.sh (JOB_UID).
JOB_UID="${SMOKE_JOB_UID:-900}"

[ -f "$IMG" ] || { echo "smoke: image not found: $IMG" >&2; exit 2; }
for tool in qemu-system-x86_64 qemu-img mkfs.ext4 dumpe2fs ssh ssh-keygen socat; do
  command -v "$tool" >/dev/null 2>&1 || { echo "smoke: missing tool: $tool" >&2; exit 2; }
done
if command -v genisoimage >/dev/null 2>&1; then
  MKISO=(genisoimage)
elif command -v xorriso >/dev/null 2>&1; then
  MKISO=(xorriso -as genisoimage)
else
  echo "smoke: missing tool: genisoimage or xorriso" >&2; exit 2
fi

ACCEL=(-machine accel=tcg -cpu max)
DEF_TIMEOUT=600 DEF_SSH_TIMEOUT=600 DEF_POWEROFF_TIMEOUT=300
if [ -e /dev/kvm ] && [ -w /dev/kvm ]; then
  ACCEL=(-enable-kvm -cpu host)
  DEF_TIMEOUT=180 DEF_SSH_TIMEOUT=120 DEF_POWEROFF_TIMEOUT=90
fi
TIMEOUT="${SMOKE_TIMEOUT:-$DEF_TIMEOUT}"
SSH_TIMEOUT="${SMOKE_SSH_TIMEOUT:-$DEF_SSH_TIMEOUT}"
POWEROFF_TIMEOUT="${SMOKE_POWEROFF_TIMEOUT:-$DEF_POWEROFF_TIMEOUT}"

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

# NoCloud seed: a volume labelled "cidata" with the files meta-data and
# user-data. The SSH key exists only for this run.
ssh-keygen -q -t ed25519 -N "" -C swapos-smoke -f "$WORK/id_ed25519"
mkdir "$WORK/seed"
printf 'instance-id: swapos-smoke\nlocal-hostname: swapos-smoke\n' > "$WORK/seed/meta-data"
printf '#alpine-config\nssh_authorized_keys:\n  - %s\n' "$(cat "$WORK/id_ed25519.pub")" \
  > "$WORK/seed/user-data"
"${MKISO[@]}" -quiet -output "$WORK/seed.iso" -volid cidata -joliet -rock \
  "$WORK/seed/user-data" "$WORK/seed/meta-data"

# A random free port on localhost, forwarded to the guest's sshd.
SSH_PORT=""
for _ in 1 2 3 4 5 6 7 8 9 10; do
  p=$((20000 + RANDOM % 20000))
  if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then SSH_PORT="$p"; break; fi
done
[ -n "$SSH_PORT" ] || { echo "smoke: no free local port found" >&2; exit 2; }

echo "smoke: accel=${ACCEL[*]} ssh=127.0.0.1:$SSH_PORT"

MON="$WORK/monitor.sock"
qemu-system-x86_64 \
  "${ACCEL[@]}" -m "$MEM" -smp 2 \
  -display none -serial "file:$LOG" \
  -monitor "unix:$MON,server,nowait" \
  -drive "file=$WORK/root.qcow2,if=virtio,format=qcow2" \
  -drive "file=$WORK/data.raw,if=virtio,format=raw" \
  -drive "file=$WORK/seed.iso,if=virtio,format=raw,readonly=on" \
  -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$SSH_PORT-:22" \
  -device virtio-net-pci,netdev=n0 \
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

# Volatile /etc, /root and /home (ADR-0016); the job user must not write them.
ovl="$(grep -o 'swapos-boot: etc-overlay=[^[:cntrl:]]*' "$LOG" | tail -n1 || true)"
want="swapos-boot: etc-overlay=ok etc=755 0:0 root=700 0:0 home=755 0:0 job-write=denied"
if [ "$ovl" = "$want" ]; then
  echo "smoke: ok - volatile /etc, /root, /home mounted; job user cannot write them"
else
  echo "smoke: FAIL - overlay line is '${ovl:-missing}', want '$want'" >&2; fail=1
fi

# swaposd is ordered after tiny-cloud's last stage, so it checks what user-data left.
if grep -q 'swapos-boot: before-swaposd tiny-cloud-final=started' "$LOG"; then
  echo "smoke: ok - tiny-cloud-final had run before swaposd started"
else
  echo "smoke: FAIL - tiny-cloud-final had not run before swaposd:" >&2
  grep -a 'swapos-boot: before-swaposd' "$LOG" >&2 || true
  fail=1
fi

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

# SSH with the key from user-data: tiny-cloud created the user and installed it.
SSH_BASE=(ssh -F /dev/null -p "$SSH_PORT"
  -o BatchMode=yes -o ConnectTimeout=10
  -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null)
SSH_KEY=("${SSH_BASE[@]}" -i "$WORK/id_ed25519" -o IdentitiesOnly=yes "$SSH_USER@127.0.0.1")

logged_in=0
deadline=$((SECONDS + SSH_TIMEOUT))
while [ "$SECONDS" -lt "$deadline" ] && kill -0 "$QPID" 2>/dev/null; do
  who="$(timeout 30 "${SSH_KEY[@]}" id -un 2>"$WORK/ssh.err" </dev/null || true)"
  if [ "$who" = "$SSH_USER" ]; then logged_in=1; break; fi
  sleep 3
done
if [ "$logged_in" -eq 1 ]; then
  echo "smoke: ok - SSH login as '$SSH_USER' with the user-data key"
  if timeout 30 "${SSH_KEY[@]}" 'if touch /etc/.swapos-smoke 2>/dev/null; then exit 1; fi' </dev/null; then
    echo "smoke: ok - the login user cannot write /etc directly"
  else
    echo "smoke: FAIL - the login user can write /etc (or the check did not run)" >&2; fail=1
  fi
  # The user is the admin (root itself is locked); the checks below need it.
  if [ "$(timeout 30 "${SSH_KEY[@]}" doas -n id -u 2>/dev/null </dev/null || true)" = 0 ]; then
    echo "smoke: ok - '$SSH_USER' can use doas without a password"
  else
    echo "smoke: FAIL - '$SSH_USER' cannot use doas without a password" >&2; fail=1
  fi
  # The job user must not see into the admin's home. "id -u" is the positive
  # control: without it a broken setpriv would look like "denied".
  as_job="doas -n setpriv --reuid=$JOB_UID --regid=$JOB_UID --clear-groups --no-new-privs --"
  homemode="$(timeout 30 "${SSH_KEY[@]}" "stat -c '%a %U:%G' /home/$SSH_USER" 2>/dev/null </dev/null || true)"
  echo "smoke: info - /home/$SSH_USER is '${homemode:-unknown}'"
  case "$homemode" in
    "700 "*) echo "smoke: ok - /home/$SSH_USER is mode 0700" ;;
    *) echo "smoke: FAIL - /home/$SSH_USER is not mode 0700" >&2; fail=1 ;;
  esac
  jobid="$(timeout 30 "${SSH_KEY[@]}" "$as_job id -u" 2>/dev/null </dev/null || true)"
  if [ "$jobid" != "$JOB_UID" ]; then
    echo "smoke: FAIL - cannot run a command as the job user (got '${jobid:-nothing}')" >&2; fail=1
  elif timeout 30 "${SSH_KEY[@]}" "if $as_job ls /home/$SSH_USER >/dev/null 2>&1; then exit 1; fi" </dev/null; then
    echo "smoke: ok - the job user cannot list /home/$SSH_USER"
  else
    echo "smoke: FAIL - the job user can list /home/$SSH_USER (or the check did not run)" >&2; fail=1
  fi
  # The running system's sshd settings, after user-data was applied.
  sshdcfg="$(timeout 30 "${SSH_KEY[@]}" doas -n /usr/sbin/sshd -T 2>/dev/null </dev/null || true)"
  for opt in passwordauthentication kbdinteractiveauthentication permitrootlogin; do
    if printf '%s\n' "$sshdcfg" | grep -qx "$opt no"; then
      echo "smoke: ok - sshd: $opt no"
    else
      echo "smoke: FAIL - sshd -T does not report '$opt no'" >&2; fail=1
    fi
  done
else
  echo "smoke: FAIL - no SSH login as '$SSH_USER' within ${SSH_TIMEOUT}s" >&2
  echo "smoke: last ssh error:" >&2
  tail -n 5 "$WORK/ssh.err" >&2 2>/dev/null || true
  echo "smoke: related serial log lines:" >&2
  grep -aiE 'tiny-cloud|nocloud|cidata|create_default_user|swapos-overlay|sshd|locked' "$LOG" \
    | tail -n 40 >&2 || true
  fail=1
fi

# Password logins are off: the server must offer public keys and nothing else.
if kill -0 "$QPID" 2>/dev/null; then
  pwout="$(timeout 30 "${SSH_BASE[@]}" -o PubkeyAuthentication=no \
    -o PreferredAuthentications=password,keyboard-interactive \
    "$SSH_USER@127.0.0.1" true 2>&1 </dev/null || true)"
  if printf '%s\n' "$pwout" | grep -q 'Permission denied (publickey)\.'; then
    echo "smoke: ok - password authentication is refused (publickey only)"
  else
    echo "smoke: FAIL - expected 'Permission denied (publickey).', got: ${pwout:-<nothing>}" >&2; fail=1
  fi
fi

# ACPI power-down: the guest stops its services, unmounts and switches off, and
# QEMU exits by itself.
if ! kill -0 "$QPID" 2>/dev/null; then
  echo "smoke: FAIL - qemu is gone before the power-down test" >&2; fail=1
elif ! printf 'system_powerdown\n' | socat -t 2 - "UNIX-CONNECT:$MON" >/dev/null; then
  echo "smoke: FAIL - cannot reach the QEMU monitor" >&2; fail=1
else
  deadline=$((SECONDS + POWEROFF_TIMEOUT))
  while [ "$SECONDS" -lt "$deadline" ] && kill -0 "$QPID" 2>/dev/null; do
    sleep 1
  done
  echo "----- serial log (shutdown, tail) -----"
  tail -n 60 "$LOG" || true
  echo "---------------------------------------"
  if kill -0 "$QPID" 2>/dev/null; then
    echo "smoke: FAIL - qemu still running ${POWEROFF_TIMEOUT}s after system_powerdown" >&2; fail=1
  else
    qrc=0
    wait "$QPID" || qrc=$?
    QPID=""
    if [ "$qrc" -eq 0 ]; then
      echo "smoke: ok - ACPI power-down, qemu exited by itself"
    else
      echo "smoke: FAIL - qemu exited with status $qrc" >&2; fail=1
    fi
    if grep -q '"msg":"stopped"' "$LOG"; then
      echo "smoke: ok - swaposd was stopped cleanly"
    else
      echo "smoke: FAIL - swaposd did not log 'stopped' during shutdown" >&2; fail=1
    fi
    # ext4 keeps the needs_recovery feature set while mounted read-write; it is
    # cleared by a clean unmount (or read-only remount).
    features="$(dumpe2fs -h "$WORK/data.raw" 2>/dev/null | grep '^Filesystem features:' || true)"
    case "$features" in
      "") echo "smoke: FAIL - cannot read the data volume's superblock" >&2; fail=1 ;;
      *needs_recovery*) echo "smoke: FAIL - data volume was not unmounted cleanly" >&2; fail=1 ;;
      *) echo "smoke: ok - data volume was unmounted cleanly" ;;
    esac
  fi
fi

# TODO(job API): start a job, kill it, assert state via the swaposd API.
# TODO(reconciliation): reboot the VM with a running job, assert it is reconciled.
# Both need a job API in swaposd (ADR-0006) and a way to reach it from the host.

exit "$fail"
