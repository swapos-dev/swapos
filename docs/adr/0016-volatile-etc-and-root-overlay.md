# ADR-0016: Volatile layers for `/etc`, `/root` and `/home`

- Status: accepted
- Date: 2026-11-27
- Amends: ADR-0008 (addendum to the read-only root it keeps)

## Context

ADR-0008 keeps a read-only root with state on the data volume. First-boot
configuration needs more than that: tiny-cloud creates a default user and installs
the SSH keys from user-data, which means writing `/etc`, the user's home under
`/home` and possibly `/root`. On a read-only root `create_default_user` fails, no key
is installed and the VM can only be used from its console. Other base services also
expect to write `/etc` (for example the DNS configuration from DHCP).

The image also carries security-relevant files in `/etc`:
`/etc/claude-code/managed-settings.json` (ADR-0010), `/etc/swapos/*` (ADR-0014) and
`sshd_config`. Whatever becomes writable must not let old state hide a newer
version of those files after an image update.

## Decision

The Alpine image mounts **volatile** layers at boot:

| Path | Mechanism | Merged root directory |
| --- | --- | --- |
| `/etc` | overlay: lower = image directory, upper and work on a tmpfs | `0755 root:root` |
| `/root` | overlay, same tmpfs | `0700 root:root` |
| `/home` | tmpfs (the image directory is empty) | `0755 root:root` |

- The tmpfs for upper and work directories is `/run/swapos-overlay`, capped at
  64 MiB, mode `0700`: only root can reach the layers directly. `/home` is a
  separate tmpfs capped at 64 MiB. All have `nosuid,nodev`.
- An overlay takes the attributes of its merged root directory from the upper
  directory, so the upper directories are created with the modes above.
- **Every boot starts from the image.** tiny-cloud keeps its own state on a tmpfs,
  so it applies user-data again on every boot. Nothing written to `/etc`, `/root`
  or `/home` survives a reboot.
- The OpenRC service `swapos-overlay` runs in the `sysinit` runlevel, which finishes
  before the `boot` and `default` runlevels start, so it precedes `bootmisc`,
  `hostname`, `networking`, tiny-cloud, `swapos-hostkeys`, `sshd` and `swaposd`.
- **All or nothing.** If any mount or the check of the resulting modes fails, the
  service removes what it mounted, writes the reason to the console and fails. The
  boot goes on with the read-only directories: console access only.
  `swapos-bootinfo` prints `swapos-boot: etc-overlay=ok|failed …` with the modes and
  whether the job user can write there.
- The layers stay mounted during shutdown (`localmount` is told to skip them).

`swaposd` is also ordered after tiny-cloud's final stage, so its start-up checks see
what user-data changed. This is ordering only: `swaposd` starts when tiny-cloud
failed, too. Its `start_pre` sets every directory directly in `/home` to mode 0700
(symlinks are not followed), so the job user cannot read the admin's home.

The root account is locked, SSH accepts public keys only and refuses root logins
(set at the top of `sshd_config` and verified with `sshd -T` when the image is
built), and the image contains no password or key. The account that tiny-cloud
creates is the administrator and uses `doas`; jobs run with `no_new_privs`
(ADR-0014), so a setuid program gives them nothing.

## Consequences

- SSH and NoCloud user-data work; the seed has to be attached on every boot. Without
  it a reboot leaves no login user.
- A new image's files in `/etc` always take effect; there is no upgrade merge.
- Changes made by hand (users, passwords, `rc-update`, files in `/etc`) are lost at
  reboot. Per-boot identities such as a generated machine id change. What must
  persist stays on the data volume (job data, Docker, tailscale, SSH host keys).
- Whoever supplies user-data can change anything in `/etc` for that boot, including
  the managed settings or the SSH settings. That is the operator's own first-boot
  channel and is trusted like the image itself; `swaposd` still checks owner, mode
  and content of the managed settings each time it starts, which is after user-data
  has been applied. A change made later is seen at the next start.
- A tiny-cloud stage that hangs delays `swaposd`.
- A user added after `swaposd` started has a home with the default mode until
  the service is restarted (`rc-service swaposd restart`; a respawn of a crashed daemon
  does not redo it). Only real directories directly in `/home` are covered, not symlinked
  or external homes.
- Writes use RAM, bounded by the two caps. The files of `/etc` and `/root` share one
  of them, so filling it from `/root` also stops writes to `/etc`.
- Persistent admin settings come from the first-boot wizard: explicit settings
  applied onto the fresh `/etc`, not a saved copy of it
  ([ADR-0017](0017-first-boot-configuration.md)). With a saved admin the seed is
  no longer needed to log in.

## Alternatives

- **Persistent upper layer on the data volume.** Users and keys would survive a
  reboot, but a file once copied up hides the lower file forever: a new image could
  not replace `managed-settings.json`, `/etc/swapos/*`, `sshd_config` or the
  account files, so a security fix would silently not apply. Anything that ever
  gained write access would also persist. Merging on upgrade needs rules per file.
  It would make early boot depend on the data volume. Rejected.
- **Writable root file system:** gives up the read-only root of ADR-0008. Rejected.
- **tmpfs copies of `/etc` and `/root`:** needs a copy step and RAM for every file;
  an overlay gives the same result for only what changes. Rejected.
- **Writable bind mounts for single files:** the set of files tiny-cloud writes
  depends on user-data and changes between versions. Rejected.
