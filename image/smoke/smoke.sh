#!/usr/bin/env bash
# Boot a SwapOS image in QEMU and check it came up. Shared by all image variants
# (ADR-0008 rule 5): it only relies on the serial console, NoCloud user-data, SSH
# and ACPI, not on the init system.
#
# Usage: image/smoke/smoke.sh <image.qcow2>
# Env:   SMOKE_TIMEOUT           seconds to wait for swaposd (180; 600 without KVM)
#        SMOKE_SSH_TIMEOUT       then seconds to wait for an SSH login (120; 600);
#                                "swapos init" gets this plus 300
#        SMOKE_POWEROFF_TIMEOUT  seconds for the ACPI power-down (90; 300)
#        SMOKE_LOG               serial log path (default out/smoke-serial.log)
#        SMOKE_MEM               guest RAM in MiB (default 1024)
#        SMOKE_SSH_USER          user that tiny-cloud creates (default alpine)
#        SMOKE_PERSIST           1: also run the "swapos init" scenario (two more
#                                boots), for images that ship the wizard. Its
#                                serial logs are <SMOKE_LOG>.init1 and .init2.
#        SMOKE_PERSIST_ACCOUNTS  1: with SMOKE_PERSIST, boot 1 also leaves a
#                                config/accounts.yaml and a placeholder login (no
#                                real token) on the data volume, and boot 2 checks
#                                that swaposd starts the account pool from it.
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

# --- Scenario 2: "swapos init" and what survives a reboot (ADR-0017) --------
# Boot 1 has the seed and one blank disk, no data volume: over SSH, as the
# user-data user, the wizard formats the disk and saves an admin with a second
# throw-away key. Boot 2 uses the same disks without the seed: the admin must be
# back, from the data volume alone.
ADMIN_USER=smokeadmin
PLOG=""

p_ok() { echo "smoke: ok - init: $*"; }
p_fail() { echo "smoke: FAIL - init: $*" >&2; fail=1; }

p_start_vm() { # extra qemu arguments
  : > "$PLOG"
  rm -f "$MON"
  qemu-system-x86_64 \
    "${ACCEL[@]}" -m "$MEM" -smp 2 \
    -display none -serial "file:$PLOG" \
    -monitor "unix:$MON,server,nowait" \
    -drive "file=$WORK/init-root.qcow2,if=virtio,format=qcow2" \
    -drive "file=$WORK/blank.raw,if=virtio,format=raw" \
    "$@" \
    -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$SSH_PORT-:22" \
    -device virtio-net-pci,netdev=n0 \
    -no-reboot &
  QPID=$!
}

# p_ssh <key> <user> <command...>; the caller gives stdin.
p_ssh() {
  local key="$1" user="$2"
  shift 2
  timeout 60 "${SSH_BASE[@]}" -i "$key" -o IdentitiesOnly=yes "$user@127.0.0.1" "$@"
}

p_wait_ssh() { # key user
  local deadline=$((SECONDS + TIMEOUT + SSH_TIMEOUT)) who
  while [ "$SECONDS" -lt "$deadline" ] && kill -0 "$QPID" 2>/dev/null; do
    who="$(p_ssh "$1" "$2" id -un 2>"$WORK/ssh.err" </dev/null || true)"
    [ "$who" = "$2" ] && return 0
    sleep 3
  done
  p_fail "no SSH login as '$2'"
  tail -n 5 "$WORK/ssh.err" >&2 2>/dev/null || true
  echo "----- serial log (tail) -----" >&2
  tail -n 80 "$PLOG" >&2 || true
  return 1
}

# The login must be refused by sshd; a connection problem is not a pass.
p_refused() { # what ssh-arguments...
  local what="$1" out
  shift
  out="$(timeout 60 "${SSH_BASE[@]}" "$@" true 2>&1 </dev/null || true)"
  if printf '%s\n' "$out" | grep -q 'Permission denied (publickey)\.'; then
    p_ok "$what is refused"
  else
    p_fail "$what: expected 'Permission denied (publickey).', got: ${out:-<nothing>}"
  fi
}

p_power_off() {
  if ! printf 'system_powerdown\n' | socat -t 2 - "UNIX-CONNECT:$MON" >/dev/null; then
    p_fail "cannot reach the QEMU monitor"
    return 1
  fi
  local deadline=$((SECONDS + POWEROFF_TIMEOUT)) qrc=0 features
  while [ "$SECONDS" -lt "$deadline" ] && kill -0 "$QPID" 2>/dev/null; do
    sleep 1
  done
  if kill -0 "$QPID" 2>/dev/null; then
    p_fail "qemu still running ${POWEROFF_TIMEOUT}s after system_powerdown"
    tail -n 60 "$PLOG" >&2 || true
    return 1
  fi
  wait "$QPID" || qrc=$?
  QPID=""
  [ "$qrc" -eq 0 ] || { p_fail "qemu exited with status $qrc"; return 1; }
  features="$(dumpe2fs -h "$WORK/blank.raw" 2>/dev/null | grep '^Filesystem features:' || true)"
  case "$features" in
    "") p_fail "no ext4 file system on the formatted disk"; return 1 ;;
    *needs_recovery*) p_fail "data volume was not unmounted cleanly"; return 1 ;;
    *) p_ok "power-down; the data volume was unmounted cleanly" ;;
  esac
}

persist_scenario() {
  echo "smoke: scenario 2: swapos init, then a boot without the seed"
  qemu-img create -q -f qcow2 -F qcow2 -b "$IMG_ABS" "$WORK/init-root.qcow2"
  # All zeros, and at least the 1 GiB the wizard asks for. It is the second disk.
  truncate -s 1G "$WORK/blank.raw"
  ssh-keygen -q -t ed25519 -N "" -C swapos-smoke-admin -f "$WORK/id_admin"
  local seed_key="$WORK/id_ed25519" admin_key="$WORK/id_admin" out rc got

  # --- boot 1: seed and blank disk ---
  PLOG="$LOG.init1"
  p_start_vm -drive "file=$WORK/seed.iso,if=virtio,format=raw,readonly=on"
  p_wait_ssh "$seed_key" "$SSH_USER" || return 1
  p_ok "SSH login as '$SSH_USER' without a data volume"

  # The wizard reads the whole 1 GiB disk before formatting it. That takes seconds
  # with KVM and much longer without, so the limit grows with SSH_TIMEOUT (420
  # with KVM, 900 without).
  rc=0
  out="$(printf '/dev/vdb\n%s\n%s\n\n' "$ADMIN_USER" "$(cat "$admin_key.pub")" |
    timeout $((SSH_TIMEOUT + 300)) "${SSH_BASE[@]}" -i "$seed_key" -o IdentitiesOnly=yes "$SSH_USER@127.0.0.1" \
      doas -n /usr/bin/swapos init 2>&1)" || rc=$?
  echo "----- swapos init -----"
  printf '%s\n' "$out"
  echo "-----------------------"
  if [ "$rc" -ne 0 ]; then
    p_fail "swapos init exited with status $rc"
    return 1
  fi
  p_ok "swapos init succeeded with piped answers"
  got="$(printf '%s\n' "$out" | grep -c 'blank disk:' || true)"
  if [ "$got" = 1 ] && printf '%s\n' "$out" | grep -q 'blank disk:  /dev/vdb, 1\.0 GiB'; then
    p_ok "only the blank disk was offered"
  else
    p_fail "want exactly /dev/vdb as a blank disk"
  fi
  if printf '%s\n' "$out" | grep -q 'all 1073741824 bytes read: the disk is blank'; then
    p_ok "the whole disk was read before it was formatted"
  else
    p_fail "no line saying that all of /dev/vdb was read"
  fi
  # The disk of / and the seed.
  for dev in /dev/vda /dev/vdc; do
    if printf '%s\n' "$out" | grep -q "not offered: $dev "; then
      p_ok "$dev was not offered"
    else
      p_fail "no 'not offered' line for $dev"
    fi
  done

  got="$(p_ssh "$seed_key" "$SSH_USER" doas -n /sbin/blkid -p -s LABEL -o value /dev/vdb 2>/dev/null </dev/null || true)"
  if [ "$got" = swapos-data ]; then p_ok "/dev/vdb is labelled swapos-data"; else p_fail "label is '$got'"; fi
  got="$(p_ssh "$seed_key" "$SSH_USER" "doas -n stat -c '%a %u:%g' /var/lib/swapos /var/lib/swapos/config /var/lib/swapos/config/admin.json" 2>/dev/null </dev/null | tr '\n' ',' || true)"
  if [ "$got" = "700 0:0,700 0:0,600 0:0," ]; then
    p_ok "data volume, config directory and admin.json are private to root"
  else
    p_fail "modes are '$got', want '700 0:0,700 0:0,600 0:0,'"
  fi

  # Running it again changes nothing.
  rc=0
  out="$(printf '\n' | timeout 120 "${SSH_BASE[@]}" -i "$seed_key" -o IdentitiesOnly=yes \
    "$SSH_USER@127.0.0.1" doas -n /usr/bin/swapos init 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ] && printf '%s\n' "$out" | grep -q 'Already mounted: /dev/vdb' &&
    printf '%s\n' "$out" | grep -q "Configured: admin \"$ADMIN_USER\""; then
    p_ok "a second run reports what is configured and keeps it"
  else
    p_fail "second run (status $rc): $out"
  fi
  if [ "$(p_ssh "$admin_key" "$ADMIN_USER" id -un 2>/dev/null </dev/null || true)" = "$ADMIN_USER" ]; then
    p_ok "the new admin can log in right away"
  else
    p_fail "the new admin cannot log in on the first boot"
  fi
  if [ "${SMOKE_PERSIST_ACCOUNTS:-0}" = 1 ]; then
    # What the wizard would leave: a policy and a login for the account "smoke".
    # The login is a placeholder, never a real token.
    printf 'accounts:\n  - name: smoke\n    kind: subscription\n' |
      p_ssh "$seed_key" "$SSH_USER" "doas -n sh -c 'umask 077; cat > /var/lib/swapos/config/accounts.yaml'" || true
    printf '{"claudeAiOauth":{"accessToken":"smoke-placeholder-not-a-token"}}\n' |
      p_ssh "$seed_key" "$SSH_USER" "doas -n sh -c 'umask 077; mkdir -p /var/lib/swapos/accounts/smoke; cat > /var/lib/swapos/accounts/smoke/.credentials.json'" || true
    got="$(p_ssh "$seed_key" "$SSH_USER" "doas -n stat -c '%a %u' /var/lib/swapos/config/accounts.yaml" 2>/dev/null </dev/null || true)"
    if [ "$got" = "600 0" ]; then p_ok "a saved account policy is on the data volume"; else p_fail "saved policy is '$got'"; fi
  fi
  p_power_off || return 1

  # --- boot 2: the same disks, no seed ---
  PLOG="$LOG.init2"
  p_start_vm
  p_wait_ssh "$admin_key" "$ADMIN_USER" || return 1
  p_ok "after a reboot without the seed, '$ADMIN_USER' logs in with the saved key"
  local fp
  fp="$(ssh-keygen -l -f "$admin_key.pub" | awk '{ print $2 }')"
  if grep -a -q -F "swapos-admin: ok user=$ADMIN_USER keys=$fp" "$PLOG"; then
    p_ok "the boot service set up the admin and printed the key fingerprint"
  else
    p_fail "no 'swapos-admin: ok user=$ADMIN_USER keys=$fp' on the console"
    grep -a 'swapos-admin' "$PLOG" >&2 || true
  fi
  got="$(p_ssh "$admin_key" "$ADMIN_USER" doas -n id -u 2>/dev/null </dev/null || true)"
  if [ "$got" = 0 ]; then p_ok "the admin can use doas"; else p_fail "doas does not work (got '$got')"; fi
  got="$(p_ssh "$admin_key" "$ADMIN_USER" "stat -c %a /home/$ADMIN_USER /home/$ADMIN_USER/.ssh /home/$ADMIN_USER/.ssh/authorized_keys" 2>/dev/null </dev/null | tr '\n' ' ' || true)"
  if [ "$got" = "700 700 600 " ]; then p_ok "home and key file modes"; else p_fail "modes are '$got', want '700 700 600 '"; fi
  got="$(p_ssh "$admin_key" "$ADMIN_USER" "awk '\$2 == \"/var/lib/swapos\" { print \$1 }' /proc/mounts" 2>/dev/null </dev/null || true)"
  if [ "$got" = /dev/vdb ]; then p_ok "the formatted disk is mounted at boot"; else p_fail "data volume source is '$got'"; fi
  for _ in $(seq 1 30); do
    grep -a -q '"msg":"serving"' "$PLOG" && break
    sleep 2
  done
  if grep -a -q '"msg":"serving"' "$PLOG"; then
    p_ok "swaposd is serving on the new data volume"
  else
    p_fail "swaposd did not log 'serving' after the reboot"
  fi
  if [ "${SMOKE_PERSIST_ACCOUNTS:-0}" = 1 ]; then
    if grep -a -q 'account policy installed from the data volume (1 accounts)' "$PLOG"; then
      p_ok "the boot service installed the saved account policy"
    else
      p_fail "no 'account policy installed from the data volume' on the console"
      grep -a 'swapos-admin' "$PLOG" >&2 || true
    fi
    got="$(p_ssh "$admin_key" "$ADMIN_USER" "stat -c '%a %u' /etc/swapos/accounts.yaml" 2>/dev/null </dev/null || true)"
    if [ "$got" = "644 0" ]; then p_ok "/etc/swapos/accounts.yaml is root-owned 0644"; else p_fail "accounts.yaml is '$got'"; fi
    if grep -a -q '"msg":"account pool enabled"' "$PLOG"; then
      p_ok "swaposd started the account pool from the saved policy"
    else
      p_fail "swaposd did not log 'account pool enabled'"
    fi
  fi
  # The same command line just worked with the admin's key, so these are refusals.
  p_refused "the first boot's key for '$ADMIN_USER'" -i "$seed_key" -o IdentitiesOnly=yes "$ADMIN_USER@127.0.0.1"
  p_refused "a password login as '$ADMIN_USER'" -o PubkeyAuthentication=no \
    -o PreferredAuthentications=password,keyboard-interactive "$ADMIN_USER@127.0.0.1"
  p_power_off || return 1
}

if [ "${SMOKE_PERSIST:-0}" = 1 ]; then
  if [ -n "$QPID" ] && kill -0 "$QPID" 2>/dev/null; then
    kill -9 "$QPID" 2>/dev/null || true
    wait "$QPID" 2>/dev/null || true
    QPID=""
  fi
  persist_scenario || fail=1
fi

# TODO(job API): start a job, kill it, assert state via the swaposd API.
# TODO(reconciliation): reboot the VM with a running job, assert it is reconciled.
# Both need a job API in swaposd (ADR-0006) and a way to reach it from the host.

exit "$fail"
