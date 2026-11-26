# swapos-debian image (spike: mkosi vs debos)

Two recipes for the **same** minimal Debian 13 (trixie) image, so ADR-0008 can pick the
build tool on measured numbers (SWAPOS-56). Both are built and boot-tested only in
GitHub Actions (`.github/workflows/image-debian-spike.yml`); a build needs about 15 GB
of disk and KVM, so do not run it on a small machine.

## Layout

| Path | Purpose |
| --- | --- |
| `versions.env` | Pins: Debian snapshot timestamp, release, NVIDIA toolkit key fingerprint, tool versions |
| `common/rootfs/` | Files shared by both images: `swaposd.service`, fstab, data-volume init, ssh/journald drop-ins, `finalize.sh` |
| `common/nvidia-toolkit-repo.sh` | Fetches NVIDIA's apt key, checks the fingerprint, stages the apt source |
| `mkosi/` | `mkosi.conf`, `mkosi.repart/` (ESP + root), `mkosi.postinst.chroot` (targets mkosi v25.x) |
| `debos/swapos-debian.yaml` | debos recipe (debootstrap, overlay, apt, image-partition, grub-efi) |
| `build.sh <mkosi\|debos>` | Builds `out/swapos-debian-<tool>.{qcow2,raw}`, prints a `RESULT ...` line |
| `smoke-debian.sh` | Minimal QEMU boot test. Temporary: replaced by the shared `image/smoke/smoke.sh` (SWAPOS-29) |

## Image content

- Debian 13 from `snapshot.debian.org` at `DEBIAN_SNAPSHOT` (a bump is the OS update, ADR-0008).
  Security updates are not part of the snapshot pin (mkosi uses deb.debian.org for
  `-security`; debos has no security source configured).
- systemd, `linux-image-amd64`, cloud-init, openssh-server, containerd.
- `/usr/sbin/swaposd` (static, from `make build`) with `swaposd.service`: `Delegate=yes`,
  output to journal and console.
- Read-only root (`ro` on the kernel command line), tmpfs for `/tmp`, `/var/tmp`,
  `/var/log`, `/var/lib/cloud`. Journal is volatile. SSH host keys are created on the
  data volume at first start, never baked into the image.
- Data volume: `LABEL=swapos-data` mounted at `/var/lib/swapos` (`nofail`). It is a
  separate disk, not part of the image. On first boot `swapos-data-init.service` formats
  the first completely blank non-root disk with that label. `swaposd` and `ssh` require
  the mount, so without a data disk they stay down.
- NVIDIA: `nvidia-driver` and `firmware-misc-nonfree` from Debian non-free, kernel module
  built with **DKMS** (`nvidia-kernel-dkms`; Debian ships no prebuilt module).
  `finalize.sh` runs `dkms autoinstall` for the image kernel and fails the build if the
  module is not installed. The CI runner has no GPU, so the module is never loaded.
- NVIDIA Container Toolkit from NVIDIA's apt repo; the signing key is downloaded at build
  time and rejected unless its fingerprint equals `NVIDIA_CTK_KEY_FPR`. The toolkit
  package version is not pinned (their repo has no snapshots); the installed version is
  recorded in `/usr/share/swapos/build-info`.
- UEFI boot in both (mkosi: systemd-boot + UKI; debos: grub-efi, removable path).

## Build (CI only)

```
make build
image/debian/build.sh mkosi     # needs mkosi, systemd-repart, qemu-img
image/debian/build.sh debos     # needs debos (container or package), KVM
image/debian/smoke-debian.sh image/debian/out/swapos-debian-mkosi.qcow2 serial.log
```

`build.sh` prints, for example:
`RESULT tool=mkosi seconds=... qcow2_bytes=... raw_bytes=... raw_sha256=...`

## Known gaps (spike)

- Secure Boot / module signing (ADR-0008 rule 6) is not done.
- cloud-init state is on tmpfs, so it re-runs on every boot; a real design keeps it on the data volume.
- No A/B root, no VMDK/OVA yet.
- The smoke test checks `ro` from the kernel command line and swaposd's start line only.
