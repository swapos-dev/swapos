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
mkdir -p /var/lib/swapos

# --- Agent hooks as managed settings (ADR-0010) -----------------------------
# A root-owned file that Claude Code reads above every project, user and flag
# setting, so a job cannot switch the hooks off. The root is read-only at run
# time, so it stays as built. swaposd renders it from its own hook table and
# checks it again at every start (hooks.delivery: managed).
mkdir -p /etc/swapos
cat > /etc/swapos/swaposd.yaml <<'CONF'
swapos_binary: /usr/bin/swapos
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
rc-update add networking boot
rc-update add swapos-hostkeys default
rc-update add sshd default
rc-update add docker default
rc-update add tailscale default
rc-update add swapos-bootinfo default
rc-update add swaposd default
# tiny-cloud: Alpine-native, shell only, no Python; NoCloud datasource.
for s in tiny-cloud-boot tiny-cloud-early tiny-cloud-main tiny-cloud-final; do
  rc-update add "$s" default 2>/dev/null || true
done

# No password login; tiny-cloud injects SSH keys from user-data.
passwd -l root
sed -i 's/^#\?PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config
# Host keys off the read-only root (see swapos-hostkeys).
sed -i '/^#\?HostKey /d' /etc/ssh/sshd_config
printf 'HostKey /run/swapos/ssh/ssh_host_ed25519_key\n' >> /etc/ssh/sshd_config
echo 'sshd_disable_keygen="yes"' >> /etc/conf.d/sshd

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
