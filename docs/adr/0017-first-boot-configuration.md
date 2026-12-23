# ADR-0017: First-boot configuration as explicit settings

- Status: accepted
- Date: 2026-11-27
- Builds on: ADR-0016

## Context

ADR-0016 makes `/etc`, `/root` and `/home` volatile: every boot starts from the
image. A VM still needs an admin that survives a reboot without a NoCloud seed.
ADR-0016 left this to the first-boot wizard and asked for explicit settings, not a
saved copy of `/etc`.

## Decision

- The wizard (`swapos init`, [first boot](../first-boot.md)) saves **explicit
  settings** under `/var/lib/swapos/config/` on the data volume, one file per
  topic, each with a version number. The first is `admin.json`: a user name and
  SSH public keys. No file of `/etc` and no home directory is saved or restored.
- `swapos init apply` turns the settings into the account, the `authorized_keys`
  lines and one doas rule on the fresh `/etc` and `/home`. The OpenRC service
  `swapos-admin` runs it after the volatile layers and tiny-cloud's main stage
  (which creates users and rewrites `authorized_keys`) and before `sshd` and
  `swaposd`. The wizard runs the same code, so there is one way to set the admin
  up.
- The settings grant root, so apply is **strict and fails closed**: owner and mode
  of the data volume's root directory, the config directory and the file are
  checked on open handles (none may be writable by group or others), symlinks are
  not followed, the JSON must have exactly the known fields, and every value goes
  through the same validation as at input. Values reach other programs only as
  elements of an argument vector or on standard input, never through a shell. The
  doas rule is removed first, written last and checked with `doas -C` before it
  takes its name, so a failed run leaves none.
- The image mounts the data volume by label. Apply, and the wizard on a mounted
  volume, therefore require that **exactly one block device carries the label
  `swapos-data` and that it is the mounted one** (compared by device number). A
  second labelled disk, or a probe that fails, means no admin.
- A failure is reported on the console. It never blocks the boot or `sshd`.
- The password field of an admin that apply creates is `*`. `sshd` without PAM
  treats a field that starts with `!` as a locked account and refuses public keys
  too, and busybox `adduser -D` writes `!`. On an existing account an empty or
  locked field, also a locked hash from user-data, becomes `*`; an unlocked hash is
  kept.
- Apply never adds an unrestricted `authorized_keys` line for a key that is there
  with options, and refuses an account whose shell is `nologin` or `false`.
- The wizard saves settings only when the data volume is mounted. It formats only
  completely blank whole disks and has no way to force another one. "Completely"
  is proven by reading the whole disk before `mkfs.ext4`, however long that takes,
  and the disk must still have the identity it was listed with. `mkfs.ext4` is no
  second guard: off a terminal it overwrites an existing file system.

## Consequences

- A new image's files in `/etc` still always take effect. A newer image reads the
  same settings; a change of their format needs a new version number, and apply
  rejects versions it does not know.
- Whoever can write `config/` on the data volume can become the admin. The job
  user **does write to the same file system**: its home and state directories are
  below `job/`, bind-mounted to `/var/lib/swapos-job` (ADR-0014). It cannot write
  `config/`: that directory and `admin.json` belong to root, and the job user has
  no path into `/var/lib/swapos`, which the wizard makes 0700 on a volume it
  formats. That separation rests on file permissions and the kernel, not on a
  separate file system.
- Unlike `/etc`, the saved settings survive a reboot. **A root compromise that
  happens once can therefore persist through `admin.json`**: an attacker who was
  root can save their own key, and every later boot gives it root. A reboot does
  not undo that. The boot console prints the account and the key fingerprints so
  that a change can be noticed; nothing prevents or signs it. After a suspected
  root compromise, check or remove `config/`, or replace the data volume.
- Anyone who controls the virtual disks is trusted like the image and the
  user-data: an attached data volume brings its admin with it. A **second** disk
  with the label is refused, because it is then not known which one was mounted. A
  foreign disk that is the only one with the label cannot be told apart.
- A kept password hash from user-data makes that console password equivalent to a
  root password, because of the passwordless doas rule.
- Formatting a large disk takes as long as reading it, up to hours.
- uids are not saved. The admin's uid may differ between boots, for example when
  the seed is removed. Its home is empty at every boot, so nothing depends on it;
  files it owns on the data volume would.
- User-data and the saved admin add up: apply never removes an account or a key.
  Removing something takes effect at the next boot.
- Anything else that should persist needs its own setting and its own apply code.

## Addendum: the account policy

The data volume also holds the account policy, with the same trust as
`admin.json`. `/var/lib/swapos/config/accounts.yaml` is the persistent copy of
`/etc/swapos/accounts.yaml`; the daemon is unchanged and reads only the `/etc` file.

- `swapos init apply` has a second, independent step. It loads the saved file with
  the rules of `admin.json` (directories and file owned by root and not writable by
  group or others, no symlink, a regular file with one link, size cap 64 KiB), checks the bytes with the daemon's own parser
  (`account.ParseConfig`), and writes `/etc/swapos/accounts.yaml` atomically as a
  root-owned 0644 file. It runs whether or not an admin is saved or could be set up,
  and an error in one step never undoes the other; the exit status is non-zero if
  either failed.
- Precedence: `/etc` is fresh at every boot, so a regular file that is already
  there came from user-data and is left alone; the console says so. This holds for
  user-data applied in tiny-cloud's main stage or earlier (`swapos-admin` runs after
  it); the install never replaces a file that appears meanwhile.
- Trust: like `admin.json`, the file persists. An attacker who was root once can
  save a policy that turns the pool on, reorders, pins or excludes accounts, raises
  concurrency, and allows paid (`api_key`) accounts that have a budget. It can only
  select accounts whose credentials are already in the credential store, and it
  cannot add any. With a static `account:` in `swaposd.yaml`, an installed policy
  makes the daemon refuse to start. After a suspected root compromise, check
  `config/` as for `admin.json`.
- The wizard writes a minimal file (one account, pooling off) only if none exists.

## Alternatives

- **A saved copy of `/etc`, or of the account files:** old files would hide those
  of a new image, which ADR-0016 rejected, and anything ever written there would
  come back. Rejected.
- **A user-data file generated for tiny-cloud:** user-data comes from the
  operator's datasource. A second, stored one would need merge rules, and its
  format can run commands. Rejected.
