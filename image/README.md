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
`syslinux`, `qemu-system-x86` (smoke only).

Pins live at the top of `build.sh`: the `alpine-make-vm-image` tag and its sha256
(the build refuses to run without the hash) and the Alpine branch (`v3.22`).

## Choices

- **Init:** OpenRC with `rc_cgroup_mode="unified"` (cgroup v2).
- **Container runtime:** `docker` (engine API, in Alpine `community`). Data root
  is `/var/lib/swapos/docker`.
- **First-boot config:** `tiny-cloud` with the NoCloud datasource, not `cloud-init`:
  it is shell-only (no Python in the base image) and is Alpine's own. Other
  datasources can be added as `tiny-cloud-<name>` packages later.
- **Access:** root password is locked, SSH password login is off. Console on
  `ttyS0` (115200). SSH host keys live under `/run/swapos/ssh` (on the data
  volume when present, so they survive reboots).
- **Known gap (follow-up):** with `/etc` and `/root` read-only, tiny-cloud cannot
  create its default user or install SSH keys from user-data
  (`create_default_user` fails). This needs a writable overlay for `/etc` and
  `/root` on the data volume; until then the image is reachable on the console only.
- **Network:** `eth0` by DHCP; `tailscaled` is enabled, state on the data volume.

## Disk layout

| Mount | Source | Notes |
| --- | --- | --- |
| `/` | root partition (ext4) | `ro` in fstab; nothing writes here at runtime |
| `/tmp`, `/run` | tmpfs | 64 MiB / 32 MiB |
| `/var/log`, `/var/tmp`, `/var/cache`, `/var/lib/misc` | tmpfs | lost on reboot |
| `/var/lib/swapos` | `LABEL=swapos-data` (ext4) | `nofail`: without the disk the VM still boots, but state is not writable (root is read-only) |

Logs in `/var/log` are volatile in this version. `swaposd` also writes to the
console, so the serial log of a VM keeps them. Persistent logs are a later task.
A blank data disk is not formatted automatically yet; label it
`mkfs.ext4 -L swapos-data <dev>` until the first-boot wizard does it.

`/etc/claude-code/managed-settings.json` (0644, root, directory 0755) carries the agent
hooks and `allowManagedHooksOnly`, `/etc/swapos/swaposd.yaml` sets
`hooks.delivery: managed` and `/usr/bin/swapos` is the binary the hooks call (ADR-0010).
The build renders the file with `swaposd --print-managed-settings` and checks it with
`swaposd --check-config`; `swaposd` checks it again at every start.

`swaposd` runs under `supervise-daemon` through `/usr/libexec/swaposd-run`, which
appends its JSON log to `/var/log/swaposd.log` and to `/dev/console`.
`swapos-bootinfo` prints root mount options, the data volume source, the
cgroup filesystem type and the `swapos-cgroup` line to the console at boot. It runs
after `swaposd`.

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

Boots the qcow2 on a throw-away overlay with a labelled 256 MiB data disk
(KVM when `/dev/kvm` is usable, else TCG), serial to a log file, and checks:

- the `swaposd` `"msg":"starting"` JSON line appears within `SMOKE_TIMEOUT` (180 s);
- root is mounted read-only;
- the data volume is mounted at `/var/lib/swapos`;
- `/sys/fs/cgroup` is cgroup v2;
- `swapos-cgroup=ok` with at least `memory` and `pids` delegated;
- `/etc/claude-code/managed-settings.json` is `0644 root:root` and `/etc/claude-code` is `0755 root:root`;
- `swaposd` does not log a `managed settings …` rejection;
- `swaposd` logs `"msg":"serving"` (it did not refuse to start with `job_user`);
- `job-user=900` and `protected_hardlinks=1` in the bootinfo line (`SMOKE_JOB_UID` overrides
  the uid); `ptrace_scope=none` and a missing job socket are warnings only.

It always kills the VM on exit. It does **not** cover yet: job start/kill and
reboot reconciliation (TODO stubs; `swaposd` has no job API), networking, SSH,
cloud-init user-data, Docker or tailscale health.
