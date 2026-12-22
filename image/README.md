# SwapOS images

Image recipes (ADR-0008). Only the Alpine variant exists so far.

```
image/alpine/   build.sh, configure.sh, files/ (OpenRC scripts)
image/smoke/    smoke.sh, shared QEMU smoke test for every variant
```

## Build (`swapos-alpine`)

The image is built and booted in GitHub Actions (`.github/workflows/image-alpine.yml`),
not on developer machines or servers. To build by hand on a Linux box with root,
KVM optional:

```sh
make build                              # static bin/swaposd (CGO_ENABLED=0)
sudo image/alpine/build.sh bin/swaposd  # out/swapos-alpine.{qcow2,raw}
image/smoke/smoke.sh out/swapos-alpine.qcow2
```

Needs: `qemu-utils`, `e2fsprogs`, `util-linux`, `fdisk`, `kmod`, `curl`, `openssl`,
`syslinux`; for the smoke test also `qemu-system-x86`, `genisoimage`,
`openssh-client` and `socat`.

Pins live at the top of `build.sh`: the `alpine-make-vm-image` tag and its sha256
(the build refuses to run without the hash) and the Alpine branch (`v3.24`).

## Choices

- **Init:** OpenRC with `rc_cgroup_mode="unified"` (cgroup v2).
- **Container runtime:** `docker` (engine API, in Alpine `community`). Data root
  is `/var/lib/swapos/docker`.
- **First-boot config:** `tiny-cloud` with the NoCloud datasource, not `cloud-init`:
  it is shell-only (no Python in the base image) and is Alpine's own. Other
  datasources can be added as `tiny-cloud-<name>` packages later.
- **Access:** root password is locked and root cannot log in over SSH. SSH takes
  public keys only (password and keyboard-interactive login are off); the build fails
  if `sshd -T` does not report these three settings. The image has no default key or password;
  keys come from user-data. Console on `ttyS0` (115200). SSH host keys live under
  `/run/swapos/ssh` (on the data volume when present, so they survive reboots).
- **Network:** `eth0` by DHCP; `tailscaled` is enabled, state on the data volume.
- **Power button:** busybox `acpid` turns the ACPI power button (a hypervisor's
  "shut down", QEMU `system_powerdown`) into `poweroff`: services stop and the data
  volume is unmounted.

## First boot: user-data and SSH

Attach a NoCloud seed: a volume (ISO 9660, for example) labelled `cidata` with the
files `meta-data` and `user-data`.

```sh
printf 'instance-id: swapos-1\nlocal-hostname: swapos\n' > meta-data
printf '#alpine-config\nssh_authorized_keys:\n  - %s\n' "$(cat ~/.ssh/id_ed25519.pub)" > user-data
genisoimage -output seed.iso -volid cidata -joliet -rock user-data meta-data
```

tiny-cloud creates the user `alpine` and installs the key: `ssh alpine@<vm>`. `doas`
is installed for administration.

`/etc`, `/root` and `/home` are **volatile** (ADR-0016): every boot starts from the
image and applies user-data again. Nothing changed there by hand survives a reboot.
Keep the seed attached, or run the first-boot wizard (`doas swapos init`,
[docs/first-boot.md](../docs/first-boot.md)): it saves an admin and its SSH keys on
the data volume, and the service `swapos-admin` sets them up at every boot, with or
without a seed (ADR-0017). If the layers cannot be mounted, the console says
`swapos-overlay: FAILED …`, the directories stay read-only and there is no SSH login.

## Disk layout

| Mount | Source | Notes |
| --- | --- | --- |
| `/` | root partition (ext4) | `ro` in fstab; nothing writes here at runtime |
| `/etc` | overlay on the root directory | upper layer in `/run/swapos-overlay` (tmpfs, 64 MiB, root only, shared with `/root`); lost on reboot |
| `/root` | overlay on the root directory | as `/etc`; mode 0700 |
| `/home` | tmpfs | 64 MiB, `0755 root:root`; empty at every boot |
| `/tmp`, `/run` | tmpfs | 64 MiB / 32 MiB |
| `/var/log`, `/var/tmp`, `/var/cache`, `/var/lib/misc` | tmpfs | lost on reboot |
| `/var/lib/swapos` | `LABEL=swapos-data` (ext4) | `nofail`: without the disk the VM still boots, but state is not writable (root is read-only) |

Logs in `/var/log` are volatile in this version. `swaposd` also writes to the
console, so the serial log of a VM keeps them. Persistent logs are a later task.
A blank data disk is never formatted automatically: `swapos init` does it after you
type the device path, and only after reading the whole disk to prove that it is
blank, which takes long on a large disk
([docs/first-boot.md](../docs/first-boot.md)).

`swapos-admin` (default runlevel) runs `swapos init apply` after tiny-cloud's main
stage and before `sshd` and `swaposd`. It reports in `swapos-admin: …` lines on the
console (on success with the key fingerprints) and never blocks the boot or `sshd`,
also when the saved configuration is broken. It sets up no admin unless exactly one
disk carries the label `swapos-data` and that disk is the mounted one. The wizard runs `blkid` (the util-linux package, not busybox's),
`mkfs.ext4`, `mount`, `adduser`, `chpasswd` and `doas`; the build fails if one is
missing.

`/etc/claude-code/managed-settings.json` (0644, root, directory 0755) carries the agent
hooks and `allowManagedHooksOnly`, `/etc/swapos/swaposd.yaml` sets
`hooks.delivery: managed` and `/usr/bin/swapos` is the binary the hooks call (ADR-0010).
The build renders the file with `swaposd --print-managed-settings` and checks it with
`swaposd --check-config`; `swaposd` checks it again at every start.

`swaposd` runs under `supervise-daemon` through `/usr/libexec/swaposd-run`, which
appends its JSON log to `/var/log/swaposd.log` and to `/dev/console`.
`swapos-bootinfo` prints root mount options, the data volume source, the
cgroup filesystem type and the `swapos-cgroup` line to the console at boot. It runs
after `swaposd`. It also prints the state of the volatile layers:

```
swapos-boot: etc-overlay=ok etc=755 0:0 root=700 0:0 home=755 0:0 job-write=denied
```

`etc-overlay` is `ok` only if all three are mounted (else `failed`); `job-write` is
`denied`, `allowed` or `untested`. The service `swapos-jobprobe` takes that result
before `swaposd` starts, running as the job user in its own session with
`no_new_privs` and no input. A further line,
`swapos-boot: before-swaposd tiny-cloud-final=started`, records that user-data had
been applied by then.

`swaposd` is ordered after `tiny-cloud-final` (without depending on its success), and
its `start_pre` sets every directory directly in `/home` to mode 0700, so jobs cannot
read the admin's home. A user added later gets this at the next `swaposd` start.

### Job isolation (ADR-0014)

Agent processes do not run as root. The image sets this up:

- **User:** system group and user `swapos-job`, uid/gid `900`, shell `/sbin/nologin`,
  no password, no supplementary groups. `/etc/swapos/swaposd.yaml` has
  `job_user: swapos-job`; `job_home_root` and `job_state_dir` stay at their defaults
  below `/var/lib/swapos-job`.
- **Marker:** `/etc/swapos/job-uids` (0644 root, lists `900`) is the job-mode marker the
  policy hooks and the daemon check. `/etc/swapos` and the system policy layer
  `/etc/swapos/policies.d` are root-owned 0755. The image ships no policy file yet.
- **Job dirs on the data volume:** the root is read-only, and `/var/lib/swapos` is 0700
  (the job user must walk to its HOME), so `/var/lib/swapos-job` is an empty root 0755
  mount point in the image and the `swaposd` service `start_pre` bind-mounts
  `/var/lib/swapos/job` onto it (created root 0755). `swaposd` then creates `home/` and
  `state/` (0711) itself. Without the data volume the bind mount fails, the service
  logs a warning and `swaposd` refuses to start.
- **Sysctls** in `/etc/sysctl.d/`, one file each: `fs.protected_hardlinks=1`
  (required: `swaposd` refuses to start with `job_user` without it),
  `fs.protected_symlinks=1`, `kernel.yama.ptrace_scope=1`. The `sysctl` OpenRC service is
  in the boot runlevel and `swaposd` has `need sysctl`. If the kernel has no Yama the
  ptrace file simply fails to apply and `swapos-bootinfo` prints `ptrace_scope=none`.
- **Cgroups:** with `job_user` every job starts inside its cgroup (Linux 5.7+, cgroup v2),
  so the cgroup setup above is a requirement, not an option.
- **Job socket:** `/run/swapos/job/job.sock` comes with a later daemon change. The
  image sets nothing for it; bootinfo prints `job-socket=missing` until it exists.

`swapos-bootinfo` prints two more console lines:

```
swapos-boot: job-user=900 protected_hardlinks=1 ptrace_scope=1     (uid or "missing"; "none" without Yama)
swapos-boot: job-socket=<mode owner:group>                         (or "missing")
```

### cgroup layout

```
/sys/fs/cgroup                 cgroup.subtree_control: cpu memory io pids
├── swaposd/                   OpenRC's own group for the service (rc_cgroup_mode=unified); holds swaposd
└── swapos/                    created by swaposd's start_pre; no processes; subtree_control: cpu memory io pids
    └── <job>/                 one group per job, made by swaposd (internal/cgroup); limits applied here
```

`swaposd` resolves `cgroup_root: auto` to `/sys/fs/cgroup/swapos`. cgroup v2 forbids
processes in a group that delegates controllers to children, so the daemon must not
live in `swapos`; OpenRC puts it in the sibling `swaposd`. The `start_pre` of the
service enables only the controllers listed in `cgroup.controllers`, logs any
failure and never blocks the daemon. The console line is
`swapos-boot: swapos-cgroup=ok controllers=cpu,memory,io,pids` (or `missing`).

## Smoke test (`image/smoke/smoke.sh`)

Boots the qcow2 on a throw-away overlay with a labelled 256 MiB data disk and a
NoCloud seed holding an SSH key made for the run (KVM when `/dev/kvm` is usable, else
TCG with longer timeouts), serial to a log file, and checks:

- the `swaposd` `"msg":"starting"` JSON line appears within `SMOKE_TIMEOUT` (180 s);
- root is mounted read-only;
- the data volume is mounted at `/var/lib/swapos`;
- `/sys/fs/cgroup` is cgroup v2;
- `swapos-cgroup=ok` with at least `memory` and `pids` delegated;
- `/etc/claude-code/managed-settings.json` is `0644 root:root` and `/etc/claude-code` is `0755 root:root`;
- `swaposd` does not log a `managed settings …` rejection;
- `swaposd` logs `"msg":"serving"` (it did not refuse to start with `job_user`);
- `job-user=900` and `protected_hardlinks=1` in the bootinfo line (`SMOKE_JOB_UID` overrides
  the uid); `ptrace_scope=none` and a missing job socket are warnings only;
- the `etc-overlay=ok …` line, including `job-write=denied`, and
  `tiny-cloud-final=started` before `swaposd`;
- SSH login (port forwarded on `127.0.0.1` only) as the user-data user `alpine`
  within `SMOKE_SSH_TIMEOUT`; that this user cannot write `/etc` directly but can use
  `doas`; that `/home/alpine` is mode 0700 and the job user cannot list it; that
  `sshd -T` reports password, keyboard-interactive and root login off; and that the
  server offers public key authentication only;
- ACPI power-down through the QEMU monitor: QEMU exits by itself within
  `SMOKE_POWEROFF_TIMEOUT` (90 s with KVM), `swaposd` logs `"msg":"stopped"` and the
  data volume was unmounted cleanly.

With `SMOKE_PERSIST=1` (set by the Alpine workflow) a second scenario follows, with
two more boots of a fresh overlay:

1. with the seed and one blank 1 GiB disk, no data volume: over SSH, as the
   user-data user, `doas swapos init` gets its answers on standard input, reads the
   whole disk, formats it and saves an admin with a second throw-away key. Only that disk may be
   offered (not the root disk or the seed), the files must be private to root, a
   second run must keep everything, and the volume must be unmounted cleanly at
   power-off;
2. the same disks **without the seed**: the admin logs in with the saved key and can
   use `doas`, the volume is mounted from the formatted disk and `swaposd` serves;
   the first boot's key is refused for the admin, and so is password login.

With `SMOKE_PERSIST_ACCOUNTS=1` as well, boot 1 leaves a saved
`config/accounts.yaml` and a placeholder login (no real token) on the data volume,
and boot 2 checks that `swapos init apply` installed the policy (root-owned 0644)
and that `swaposd` logged `account pool enabled`. It is off by default.

Its serial logs are `<SMOKE_LOG>.init1` and `.init2`.

It needs `genisoimage` (or `xorriso`), `ssh`, `socat` and `dumpe2fs` besides QEMU. It
kills a VM that is still running on exit. It does **not** cover yet: job start/kill
and reboot reconciliation (TODO stubs; `swaposd` has no job API), Docker or tailscale
health.
