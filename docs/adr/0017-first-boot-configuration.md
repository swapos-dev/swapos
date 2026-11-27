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
  checked on open handles, symlinks are not followed, the JSON must have exactly
  the known fields, and every value goes through the same validation as at input.
  Values reach other programs only as elements of an argument vector or on
  standard input, never through a shell. The doas rule is written last and checked
  with `doas -C` before it takes its name.
- A failure is reported on the console. It never blocks the boot or `sshd`.
- The password field of the admin is `*`. `sshd` without PAM treats a field that
  starts with `!` as a locked account and refuses public keys too, and busybox
  `adduser -D` writes `!`.
- The wizard saves settings only when the data volume is mounted. It formats only
  completely blank whole disks and has no way to force another one.

## Consequences

- A new image's files in `/etc` still always take effect. A newer image reads the
  same settings; a change of their format needs a new version number, and apply
  rejects versions it does not know.
- Whoever can write the data volume can become the admin. On the running system
  that is root only (`/var/lib/swapos` is 0700 and the job user cannot reach it,
  ADR-0014). Anyone who controls the virtual disk is trusted like the image and
  the user-data, and an attached data volume brings its admin with it.
- uids are not saved. The admin's uid may differ between boots, for example when
  the seed is removed. Its home is empty at every boot, so nothing depends on it;
  files it owns on the data volume would.
- User-data and the saved admin add up: apply never removes an account or a key.
  Removing something takes effect at the next boot.
- Anything else that should persist needs its own setting and its own apply code.

## Alternatives

- **A saved copy of `/etc`, or of the account files:** old files would hide those
  of a new image, which ADR-0016 rejected, and anything ever written there would
  come back. Rejected.
- **A user-data file generated for tiny-cloud:** user-data comes from the
  operator's datasource. A second, stored one would need merge rules, and its
  format can run commands. Rejected.
