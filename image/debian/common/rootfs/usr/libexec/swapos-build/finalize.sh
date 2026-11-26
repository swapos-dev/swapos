#!/bin/bash
# Runs inside the image chroot as the last build step (both tools). Removes itself.
set -euo pipefail

# NVIDIA module: DKMS (Debian ships no prebuilt nvidia modules). Build for every
# installed kernel explicitly; apt hooks in a chroot would target the build host's kernel.
built=0
for k in /lib/modules/*; do
  kver=$(basename "$k")
  [ -e "/usr/src/linux-headers-$kver" ] || { echo "no headers for $kver" >&2; continue; }
  dkms autoinstall -k "$kver"
  built=1
done
[ "$built" = 1 ] || { echo "DKMS: no kernel with headers found" >&2; exit 1; }
dkms status | tee /dev/stderr | grep -q 'nvidia.*installed' || { echo "nvidia module not installed" >&2; exit 1; }

# No NVIDIA module may be force-loaded at boot: with no GPU present the load fails
# ("NVRM: No NVIDIA GPU found") and systemd-modules-load.service goes red. Remove nvidia
# lines from modules-load.d. The modules still load on demand: they carry PCI modaliases,
# so udev loads them only when matching hardware exists.
for d in /etc/modules-load.d /usr/lib/modules-load.d; do
  [ -d "$d" ] || continue
  for f in "$d"/*.conf; do
    [ -e "$f" ] || continue
    grep -qi '^[[:space:]]*nvidia' "$f" || continue
    echo "removing forced nvidia module load from $f" >&2
    sed -i '/^[[:space:]]*nvidia/Id' "$f"
  done
done

# Mountpoints named in fstab must exist in the image: the root is read-only, so systemd
# cannot create them at boot, and a failed mount of a non-nofail entry sends the boot
# to emergency mode (where a locked root account leaves no way in).
install -d /var/lib/swapos /var/lib/cloud /var/lib/systemd /var/tmp /var/log /tmp

# Containers: register the NVIDIA runtime with containerd (non-fatal, reported).
nvidia-ctk runtime configure --runtime=containerd || echo "WARN: nvidia-ctk containerd config failed" >&2

# Never ship host keys or a machine-id baked into the image.
rm -f /etc/ssh/ssh_host_*
rm -f /etc/machine-id
: >/etc/machine-id

systemctl enable swaposd.service swapos-data-init.service swapos-boot-report.service ssh.service containerd.service
# The root (and /boot on it) is read-only: growing the root partition and GRUB's
# boot-success record both need to write there and only fail every boot.
systemctl mask systemd-growfs-root.service grub-common.service
# cloud-init unit names changed across releases (Debian 13 has cloud-init-main and
# cloud-init-network instead of cloud-init.service): enable what this release ships.
for u in cloud-init-local cloud-init-main cloud-init-network cloud-init cloud-config cloud-final; do
  if [ -e "/usr/lib/systemd/system/$u.service" ] || [ -e "/lib/systemd/system/$u.service" ]; then
    systemctl enable "$u.service"
  fi
done

install -d /usr/share/swapos
dpkg-query -W nvidia-container-toolkit nvidia-driver nvidia-kernel-dkms >/usr/share/swapos/build-info || true

# mkosi images carry no apt; debos images do.
if command -v apt-get >/dev/null 2>&1; then apt-get clean; fi
rm -rf /var/lib/apt/lists/* /usr/libexec/swapos-build
