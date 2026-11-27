# First boot: `swapos init`

`swapos init` is the first-boot wizard of the Alpine image. This version sets up
the data volume and one admin user with SSH keys. Agent account login and joining
a private network are not part of it yet.

`/etc`, `/root` and `/home` are rebuilt at every boot
([ADR-0016](adr/0016-volatile-etc-and-root-overlay.md)), so the wizard saves a few
explicit settings on the data volume and the image applies them again at each
boot ([ADR-0017](adr/0017-first-boot-configuration.md)).

## Before you start

- Boot the VM with a NoCloud seed that holds your SSH key
  ([image/README.md](../image/README.md)). The image has no password for any
  account, so the seed is how you get in the first time: a console shows a login
  prompt that nothing can pass.
- Attach one empty disk of at least 1 GiB for the data volume, unless the VM
  already has one labelled `swapos-data`.

## Run it

```sh
ssh -t alpine@<vm> doas swapos init
```

It must run as root and refuses otherwise. Every step shows what is already
configured and can be skipped with an empty answer, so running it again is safe.

### 1. Data volume

If `/var/lib/swapos` is already a mounted ext4 volume, the wizard says so and goes
on. If something else is mounted there (a tmpfs, a read-only or a bind mount), it
stops with an error. If a file system labelled `swapos-data` exists but is not
mounted, it formats nothing: check that file system and reboot.

Otherwise it offers only **completely blank whole disks** and lists why it does
not offer the others. A disk is offered only if all of this holds:

- a real disk (not loop, RAM, device mapper, RAID or optical), not removable, not
  read-only, at least 1 GiB;
- no partitions, nothing built on it, not mounted, not used as swap, not the disk
  that holds `/`, and it can be opened exclusively;
- its first and last 4 MiB contain only zeros;
- `blkid -p` finds no partition table and no file system, RAID or LVM signature.

If any of these checks cannot be made or gives an unclear result, the disk is not
offered. There is **no option that formats a disk that is not blank**. To reuse a
disk, empty it yourself first, after making sure that you have the right device;
removing the signatures alone is not enough while there is still data at its start
or end.

To format a disk you type its full path, for example `/dev/vdb`. Anything else
formats nothing. The checks run again immediately before `mkfs.ext4`, which gets
no force flag. The volume is then labelled `swapos-data`, mounted and made private
to root.

The following steps need the data volume. Without it the wizard ends there,
because settings saved anywhere else would be gone after a reboot.

After formatting, **reboot** when the wizard has finished (`doas reboot`), so that
all services start on the new volume. The SSH host key changes once with that
reboot, because host keys then live on the data volume.

### 2. Admin user and SSH keys

The user name is 1 to 31 characters of `a-z`, `0-9`, `_` and `-`, starting with a
letter or `_`. `root`, `swapos-job`, system accounts (uid below 1000, and
`nobody`) and names already used by a group are refused. The name of the user that
your user-data creates (for example `alpine`) is fine.

Paste one or more public keys, one per line, and end with an empty line. Accepted
types: `ssh-ed25519`, `ssh-rsa`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`,
`ecdsa-sha2-nistp521`, `sk-ssh-ed25519@openssh.com` and
`sk-ecdsa-sha2-nistp256@openssh.com`. Lines with `authorized_keys` options are
refused. A rejected line is reported and left out. If you paste a private key by
mistake, the wizard refuses it, saves nothing and exits.

The result is saved in `/var/lib/swapos/config/admin.json` (directory 0700, file
0600, owned by root):

```json
{
  "version": 1,
  "username": "admin",
  "ssh_keys": ["ssh-ed25519 AAAA... me@laptop"]
}
```

### 3. Apply

The admin is set up right away, and again at every boot by `swapos init apply`
(OpenRC service `swapos-admin`):

- the user is created if it does not exist; no password works for it;
- its home and `~/.ssh` become mode 0700, and the saved keys are added to
  `authorized_keys`. Keys that are already there, for example from user-data,
  stay;
- `/etc/doas.d/swapos-admin.conf` lets this user, with no password, run anything
  as root.

After the first reboot the seed is no longer needed to log in as the admin. If it
stays attached, user-data is applied too, and its user and keys exist next to the
admin.

If you replace the admin or remove a key, the old account and keys stay on the
running system until the next reboot (only the doas rule changes at once).

## When something is wrong

`swapos init apply` is strict: `admin.json` and its directory must belong to root
and not be writable by others, no symlinks are followed, unknown fields are
rejected and every value is checked again. If anything is off, it sets up nothing
further, gives no doas rule and prints the reason on the console:

```
swapos-admin: FAILED: "..."
```

This never stops the boot or `sshd`. Other console lines are
`swapos-admin: ok user=<name>`, `swapos-admin: no admin is configured` and
`swapos-admin: no data volume; nothing to apply`. To fix a broken configuration,
log in with a seed and run `doas swapos init` again.

## Answers on standard input

Every question takes one line, so answers can be piped in. A line counts only if
it ends in a newline, and key input counts only with its closing empty line. For
a machine with one blank disk and nothing configured:

```sh
printf '%s\n' /dev/vdb admin "$(cat ~/.ssh/id_ed25519.pub)" '' |
  ssh alpine@<vm> doas swapos init
```

Which questions appear depends on what is already configured (an existing data
volume asks nothing; an existing admin asks `Replace it? [y/N]`). Check the state
before you script it. The exit status is 0 on success, including skipped steps,
1 on a failure and 2 on wrong usage.
