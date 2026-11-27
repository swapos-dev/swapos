# Boot a CI-built image on a test host (`image/vm/`)

Downloads the `swapos-alpine` qcow2 that CI built and boots it under QEMU/KVM, without
installing QEMU on the host (a small container is used when `qemu-system-x86_64` is
missing). It is for **developer and test hosts**, not production servers: a VM takes
RAM (2 GiB by default) and disk.

```sh
image/vm/fetch.sh            # newest successful image-alpine run on main
image/vm/up.sh               # boots images/LATEST, waits for swaposd
tail -f ~/.cache/swapos-vm/run/serial.log
image/vm/down.sh             # shutdown, removes run/ (and the container)
image/vm/down.sh --purge     # also removes downloaded images and the QEMU image
```

## Requirements

- `bash`, `gh` (logged in, for `fetch.sh`), `sha256sum`, `df`, `awk`, `truncate`.
- Either `qemu-system-x86_64`, `qemu-img`, `mkfs.ext4` on `PATH`, **or** `docker`. Missing
  tools are taken from the container `swapos-vm-qemu:local`, built on first use from
  `image/vm/Dockerfile` (`alpine:3.22` + `qemu-system-x86_64 qemu-img e2fsprogs socat`).
- `/dev/kvm` writable for the user. Without it the VM runs under TCG with a warning
  (slow; raise `SWAPOS_VM_TIMEOUT`).
- No sudo is used.

## Scripts

| Script | What it does |
| --- | --- |
| `fetch.sh [run-id]` | `gh run download` of artifact `swapos-alpine-qcow2` (newest successful hand-started `image-alpine` run on `main`, or the given run; only those runs keep the image) into `images/swapos-alpine-<run>.qcow2`, with `.run-id`, `.sha256` and `images/LATEST`. CI keeps artifacts 3 days. |
| `up.sh [image.qcow2]` | disk guard, throw-away overlay + labelled data disk, start QEMU, wait for the `"msg":"starting"` swaposd line, print a summary. Refuses if a VM from a previous `up.sh` is still running. |
| `down.sh [--purge]` | ACPI power-down through the QEMU monitor, kill after 90 s, remove container and `run/`. `--purge` also removes `images/` and `swapos-vm-qemu:local`. |

## Environment

| Variable | Default | Meaning |
| --- | --- | --- |
| `SWAPOS_VM_DIR` | `~/.cache/swapos-vm` | everything lives here (`images/`, `run/`); nothing outside it is touched |
| `SWAPOS_REPO` | repo of the current directory | `owner/name` for `fetch.sh` |
| `SWAPOS_VM_MIN_FREE_GB` | `5` | disk guard threshold |
| `SWAPOS_VM_DATA_MB` | `1024` | data disk size |
| `SWAPOS_VM_MEM` | `2048` | guest RAM, MiB |
| `SWAPOS_VM_CPUS` | `2` | guest vCPUs |
| `SWAPOS_VM_SSH_PORT` | `2222` | `127.0.0.1` port forwarded to guest port 22 |
| `SWAPOS_VM_TIMEOUT` | `180` | seconds to wait for swaposd |
| `SWAPOS_VM_SEED` | none | NoCloud seed image (label `cidata`), attached read-only |

## Disk guard and disk use

`up.sh` prints the free space of the filesystem holding `SWAPOS_VM_DIR` and refuses to
start below `SWAPOS_VM_MIN_FREE_GB`. The guest writes into a qcow2 overlay on top of the
downloaded image (the image itself is never modified). The overlay is created with the
base image's virtual size, so it can grow to at most about that size; the data disk is a
fixed-size sparse file (`SWAPOS_VM_DATA_MB`). `down.sh` deletes both.

## Layout of `run/`

`root.qcow2` (overlay), `data.raw` (ext4, `LABEL=swapos-data`), `serial.log` (serial
console), `monitor.sock` (QEMU monitor), `qemu.pid` (native mode only). In container mode
the container is named `swapos-vm` and the SSH port is published on `127.0.0.1` only.

## SSH

The image has no default login. Make a NoCloud seed with your public key (see "First
boot" in `image/README.md`) and start the VM with it:

```sh
SWAPOS_VM_SEED=$PWD/seed.iso image/vm/up.sh
ssh -p 2222 alpine@127.0.0.1
```

`/etc`, `/root` and `/home` in the guest are volatile (ADR-0016).
