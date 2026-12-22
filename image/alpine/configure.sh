#!/bin/sh
# Runs inside the image chroot (alpine-make-vm-image --script-chroot).
# The script's directory is mounted at /mnt: swaposd, files/.
set -eu

SRC="$(cd "$(dirname "$0")" && pwd)"

# --- swaposd ---------------------------------------------------------------
install -m 0755 "$SRC/swaposd" /usr/sbin/swaposd
install -m 0755 "$SRC/swapos" /usr/bin/swapos
mkdir -p /usr/libexec
install -m 0755 "$SRC/files/swaposd.initd" /etc/init.d/swaposd
install -m 0755 "$SRC/files/swaposd-run" /usr/libexec/swaposd-run
install -m 0755 "$SRC/files/swapos-bootinfo.initd" /etc/init.d/swapos-bootinfo
install -m 0755 "$SRC/files/swapos-hostkeys.initd" /etc/init.d/swapos-hostkeys
install -m 0755 "$SRC/files/swapos-jobprobe.initd" /etc/init.d/swapos-jobprobe
install -m 0755 "$SRC/files/swapos-admin.initd" /etc/init.d/swapos-admin
mkdir -p /var/lib/swapos

# --- First-boot wizard (ADR-0017) ---------------------------------------------
# "swapos init" runs these tools by absolute path. Fail the build, not the boot,
# if one is missing. blkid must be util-linux's: busybox's cannot probe a device.
for tool in /sbin/blkid /sbin/mkfs.ext4 /bin/mount /usr/sbin/adduser \
  /usr/sbin/chpasswd /usr/bin/doas; do
  [ -x "$tool" ] || { echo "configure.sh: missing $tool" >&2; exit 1; }
done
/sbin/blkid -V 2>&1 | grep -q util-linux || {
  echo "configure.sh: /sbin/blkid is not the util-linux one" >&2
  exit 1
}
# doas reads /etc/doas.d; apply puts the admin's rule there.
[ -d /etc/doas.d ] || { echo "configure.sh: missing /etc/doas.d" >&2; exit 1; }

# --- Volatile /etc, /root and /home (ADR-0016) ------------------------------
# Mounted in the sysinit runlevel, before anything writes there. The directories
# in the image are the lower layers of /etc and /root; /home is a mount point.
install -m 0755 "$SRC/files/swapos-overlay.initd" /etc/init.d/swapos-overlay
install -d -m 0755 -o root -g root /home
chmod 0700 /root

# --- Job user (ADR-0014) ------------------------------------------------------
# Agent processes run as this user, not as root. Fixed ids so /etc/swapos/job-uids
# (the job-mode marker the policy hooks read) can be written at build time. It has
# no password, no login shell, no supplementary groups and no sudo.
JOB_UID=900
JOB_GID=900
addgroup -S -g "$JOB_GID" swapos-job
adduser -S -D -H -h /var/lib/swapos-job -s /sbin/nologin -G swapos-job -u "$JOB_UID" swapos-job
# Mount point for the job HOME/state dirs; the data volume is bind-mounted here at
# boot (see files/swaposd.initd). swaposd creates home/ and state/ below it itself.
install -d -m 0755 -o root -g root /var/lib/swapos-job

# --- Agent hooks as managed settings (ADR-0010) -----------------------------
# A root-owned file that Claude Code reads above every project, user and flag
# setting, so a job cannot switch the hooks off. The root is read-only at run
# time and the /etc overlay is volatile (ADR-0016), so every boot starts from the
# file as built. swaposd renders it from its own hook table and checks it again
# at every start (hooks.delivery: managed).
install -d -m 0755 -o root -g root /etc/swapos
# Job-mode marker: root-owned, not writable by anyone else, lists the job uid.
printf '# uids of the SwapOS job user (ADR-0014)\n%s\n' "$JOB_UID" > /etc/swapos/job-uids
chown root:root /etc/swapos/job-uids
chmod 0644 /etc/swapos/job-uids
# System policy layer (docs/policies.md). The image ships no policy yet; it is the
# only trusted layer, so the directory exists, root-owned.
install -d -m 0755 -o root -g root /etc/swapos/policies.d
cat > /etc/swapos/swaposd.yaml <<'CONF'
swapos_binary: /usr/bin/swapos
job_user: swapos-job
hooks:
  delivery: managed
CONF
chmod 0644 /etc/swapos/swaposd.yaml
install -d -m 0755 -o root -g root /etc/claude-code
/usr/sbin/swaposd --config /etc/swapos/swaposd.yaml --print-managed-settings \
  > /etc/claude-code/managed-settings.json
chown root:root /etc/claude-code/managed-settings.json
chmod 0644 /etc/claude-code/managed-settings.json
# Fails the build when the file does not pass the daemon's own start-up check.
/usr/sbin/swaposd --config /etc/swapos/swaposd.yaml --check-config > /dev/null

# --- Kernel hardening for job isolation (ADR-0014) ---------------------------
# protected_hardlinks is required: swaposd refuses to start with job_user without it.
# One file per knob, so a kernel without Yama cannot stop the others from loading.
mkdir -p /etc/sysctl.d
printf 'fs.protected_hardlinks = 1\n' > /etc/sysctl.d/10-swapos-protected-hardlinks.conf
printf 'fs.protected_symlinks = 1\n' > /etc/sysctl.d/10-swapos-protected-symlinks.conf
printf 'kernel.yama.ptrace_scope = 1\n' > /etc/sysctl.d/10-swapos-ptrace-scope.conf
chmod 0644 /etc/sysctl.d/10-swapos-*.conf

# --- init / services (OpenRC) ---------------------------------------------
# cgroup v2 unified hierarchy (ADR-0008 rule 3).
if grep -q '^#\?rc_cgroup_mode' /etc/rc.conf; then
  sed -i 's/^#\?rc_cgroup_mode=.*/rc_cgroup_mode="unified"/' /etc/rc.conf
else
  echo 'rc_cgroup_mode="unified"' >> /etc/rc.conf
fi

echo swapos > /etc/hostname
mkdir -p /etc/network
cat > /etc/network/interfaces <<'NET'
auto lo
iface lo inet loopback

auto eth0
iface eth0 inet dhcp
NET

# Docker and tailscale keep their state on the data volume.
mkdir -p /etc/docker
printf '%s\n' '{ "data-root": "/var/lib/swapos/docker" }' > /etc/docker/daemon.json
# TODO: verify this conf.d variable name against the tailscale OpenRC package.
echo 'tailscaled_options="--state=/var/lib/swapos/tailscale/tailscaled.state"' \
  >> /etc/conf.d/tailscale

# alpine-make-vm-image enables the base boot services; add ours.
rc-update add swapos-overlay sysinit
# localmount must leave the volatile layers mounted while services still stop.
echo 'no_umounts="/etc:/root:/home:/run/swapos-overlay"' >> /etc/conf.d/localmount
rc-update add networking boot
# Applies /etc/sysctl.d; swaposd needs it (job isolation sysctls). Usually already on.
rc-update add sysctl boot 2> /dev/null || true
rc-update add swapos-hostkeys default
rc-update add swapos-admin default
rc-update add sshd default
rc-update add docker default
rc-update add tailscale default
rc-update add swapos-jobprobe default
rc-update add swapos-bootinfo default
rc-update add swaposd default

# ACPI power button: a hypervisor's "shut down" runs a normal poweroff, so
# services stop and the data volume is unmounted. busybox acpid reads input
# events; the evdev module is not loaded by itself.
mkdir -p /etc/modules-load.d /etc/acpi/PWRF
printf 'button\nevdev\n' > /etc/modules-load.d/swapos-acpi.conf
printf '#!/bin/sh\nexec /sbin/poweroff\n' > /etc/acpi/PWRF/00000080
chmod 0755 /etc/acpi/PWRF/00000080
rc-update add modules boot 2> /dev/null || true
rc-update add acpid default
# tiny-cloud: Alpine-native, shell only, no Python; NoCloud datasource.
for s in tiny-cloud-boot tiny-cloud-early tiny-cloud-main tiny-cloud-final; do
  rc-update add "$s" default 2>/dev/null || true
done

# No password login and no root login; tiny-cloud injects SSH keys from user-data.
passwd -l root
# sshd takes the first value it reads, so these go to the top, above any Include.
sed -i -E '/^[#[:space:]]*(PasswordAuthentication|KbdInteractiveAuthentication|PermitRootLogin)([[:space:]=]|$)/d' \
  /etc/ssh/sshd_config
{
  printf 'PasswordAuthentication no\n'
  printf 'KbdInteractiveAuthentication no\n'
  printf 'PermitRootLogin no\n'
  cat /etc/ssh/sshd_config
} > /etc/ssh/sshd_config.new
# Keeps the owner and mode of the original file.
cat /etc/ssh/sshd_config.new > /etc/ssh/sshd_config
rm /etc/ssh/sshd_config.new
# Host keys off the read-only root (see swapos-hostkeys).
sed -i '/^#\?HostKey /d' /etc/ssh/sshd_config
printf 'HostKey /run/swapos/ssh/ssh_host_ed25519_key\n' >> /etc/ssh/sshd_config
echo 'sshd_disable_keygen="yes"' >> /etc/conf.d/sshd
# Fail the build unless sshd itself reports these settings. The configured host key
# only exists at run time, so a temporary one is passed for the check.
keydir=$(mktemp -d)
ssh-keygen -q -N "" -t ed25519 -f "$keydir/key"
effective=$(/usr/sbin/sshd -T -f /etc/ssh/sshd_config -h "$keydir/key" \
  -C user=root,host=localhost,addr=127.0.0.1)
rm -rf "$keydir"
for want in 'passwordauthentication no' 'kbdinteractiveauthentication no' 'permitrootlogin no'; do
  printf '%s\n' "$effective" | grep -qx "$want" || {
    echo "configure.sh: sshd -T does not report '$want'" >&2
    exit 1
  }
done

# --- Disk layout: read-only root -------------------------------------------
# Keep the root entry written by alpine-make-vm-image but force ro.
awk '$2 == "/" { $4 = "ro,relatime" } { print }' /etc/fstab > /etc/fstab.new
mv /etc/fstab.new /etc/fstab
cat >> /etc/fstab <<'FSTAB'
tmpfs             /tmp            tmpfs  nosuid,nodev,mode=1777,size=64m         0 0
tmpfs             /run            tmpfs  nosuid,nodev,mode=0755,size=32m         0 0
tmpfs             /var/log        tmpfs  nosuid,nodev,noexec,mode=0755,size=64m  0 0
tmpfs             /var/tmp        tmpfs  nosuid,nodev,mode=1777,size=64m         0 0
tmpfs             /var/cache      tmpfs  nosuid,nodev,mode=0755,size=64m         0 0
tmpfs             /var/lib/misc   tmpfs  nosuid,nodev,mode=0755,size=8m          0 0
tmpfs             /var/lib/cloud  tmpfs  nosuid,nodev,mode=0755,size=16m         0 0
LABEL=swapos-data /var/lib/swapos ext4   defaults,noatime,nofail                 0 2
FSTAB
mkdir -p /var/lib/misc /var/lib/cloud /var/cache /var/tmp /var/log

# Serial console: --serial-console writes console=ttyS0 and the getty line;
# make sure the getty is there.
grep -q '^ttyS0::' /etc/inittab || \
  echo 'ttyS0::respawn:/sbin/getty -L 115200 ttyS0 vt100' >> /etc/inittab
