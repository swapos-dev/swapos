# First boot: `swapos init`

`swapos init` is the first-boot wizard of the Alpine image. This version sets up
the data volume and one admin user with SSH keys, and can store an agent account
login and join a private network. The last two are optional.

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
on, after the same checks that every boot makes:

- exactly one block device carries the label `swapos-data`, and it is the one
  mounted there ([why](#a-second-disk-with-the-same-label));
- the volume's top directory belongs to root and is not writable by group or
  others (0755 is fine).

If one of them fails, or something else is mounted there (a tmpfs, a read-only or
a bind mount), it stops with an error. If a file system labelled `swapos-data`
exists but is not mounted, it formats nothing: check that file system and reboot.

Otherwise it offers only **completely blank whole disks** and lists why it does
not offer the others. A disk is offered only if all of this holds:

- a real disk (not loop, RAM, device mapper, RAID or optical), not removable, not
  read-only, at least 1 GiB;
- no partitions, nothing built on it, not mounted, not used as swap, not the disk
  that holds `/`, and it can be opened exclusively;
- its first and last 4 MiB contain only zeros;
- `blkid -p` finds no partition table and no file system, RAID or LVM signature.

If any of these checks cannot be made or gives an unclear result, the disk is not
offered. The list shows each offered disk with its size, model and serial number
(`unknown` if the disk reports none).

To format a disk you type its full path, for example `/dev/vdb`. Anything else
formats nothing. A disk is formatted only if **all of it** reads as zeros; the two
4 MiB checks of the list do not prove that. So the wizard:

1. holds the disk exclusively (this fails while it is mounted, used as swap or
   claimed by device mapper or RAID) and reads every byte, printing its progress.
   Data anywhere, or any read error, formats nothing. **Ctrl-C** stops it, and
   nothing is formatted;
2. then repeats the checks above, and compares the disk with what it recorded when
   listing it: device number, size, model, serial number, WWID and the kernel's
   disk sequence number. A name such as `/dev/vdb` that now means another disk
   formats nothing;
3. releases the disk, compares it once more and runs `mkfs.ext4 -E nodiscard`.

These checks are the only protection of what is on the disk. `mkfs.ext4` is not
one: when it does not run on a terminal, as here, it does not look for existing
data and overwrites a file system without asking, even without a force flag. It
only refuses a device that is mounted or in use. `mkfs.ext4` itself claims the
disk, so the wizard has to release it first; in the moment between, only another
program running as root could change the disk.

There is **no option that skips the verification or formats a disk that is not
blank**. To reuse a disk, empty it yourself first, after making sure that you have
the right device. Removing the signatures is not enough: every byte must be zero.

The volume is then labelled `swapos-data`, mounted and made private to root.

**The full read takes time on large disks.** It is limited by how fast the disk
reads:

| Disk size | at 100 MB/s | at 500 MB/s |
| --- | --- | --- |
| 20 GiB | 4 minutes | under 1 minute |
| 100 GiB | 18 minutes | 4 minutes |
| 1 TiB | 3 hours | 37 minutes |
| 4 TiB | 12 hours | 2.5 hours |

A new thin-provisioned or sparse virtual disk often reads much faster than that.
The session must stay open until the end: if it is lost, nothing is formatted as
long as `mkfs.ext4` has not started. Use `ssh -t` or the console: without a
terminal, Ctrl-C in the SSH client does not reach the wizard.

The following steps need the data volume. Without it the wizard ends there,
because settings saved anywhere else would be gone after a reboot.

After formatting, **reboot** when the wizard has finished (`doas reboot`), so that
all services start on the new volume. The SSH host key changes once with that
reboot, because host keys then live on the data volume.

### 2. Admin user and SSH keys

The user name is 1 to 31 characters of `a-z`, `0-9`, `_` and `-`, starting with a
letter or `_`. `root`, `swapos-job`, system accounts (uid below 1000, and
`nobody`) and names already used by a group are refused. The name of the user that
your user-data creates (for example `alpine`) is fine, unless that account's shell
is `nologin` or `false`: `sshd` would accept the key, but run every command through
that shell, so the admin could do nothing. The wizard and apply refuse such an
account; give it a login shell in the user-data or choose another name.

Paste one or more public keys, one per line, and end with an empty line. Accepted
types: `ssh-ed25519`, `ssh-rsa`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`,
`ecdsa-sha2-nistp521`, `sk-ssh-ed25519@openssh.com` and
`sk-ecdsa-sha2-nistp256@openssh.com`. Lines with `authorized_keys` options are
refused. A rejected line is reported and left out. If you paste a private key by
mistake, at this or any other question, the wizard refuses it, reads away the rest
of the paste (press Ctrl-D if it waits for more) and exits without saving the key
or going on.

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

- the user is created if it does not exist; no password works for it (see
  [passwords](#passwords-of-an-existing-account) for an account that exists);
- its home and `~/.ssh` become mode 0700, and the saved keys are added to
  `authorized_keys`. Lines that are already there, for example from user-data,
  stay. If a saved key is already there **with options** (`restrict`, `command=`,
  `from=`, `cert-authority` and so on), no second line without options is added:
  the options keep applying, and the console says so;
- `/etc/doas.d/swapos-admin.conf` lets this user, with no password, run anything
  as root.

Apply first removes that doas rule and writes it again as its last step. If it
fails, or no admin is configured, **no rule is left**, also not one from an
earlier run or for an earlier admin. So an admin who runs `doas swapos init` and
sees apply fail has no `doas` until a later apply succeeds: after fixing the cause,
reboot, or log in with a seed.

After the first reboot the seed is no longer needed to log in as the admin. If it
stays attached, user-data is applied too, and its user and keys exist next to the
admin.

If you replace the admin or remove a key, the old account and keys stay on the
running system until the next reboot (only the doas rule changes at once).

#### Passwords of an existing account

For an account that user-data created, apply looks at the password field:

- empty, or locked (starts with `!`), **including a locked password hash** that
  user-data set: it is replaced by `*`. No password works, SSH keys do. The locked
  hash is gone until the next boot rebuilds `/etc` from the user-data, and apply
  replaces it again;
- an unlocked, real password hash: it is **kept**. SSH still refuses passwords, but
  the password works on the console, and because the account has passwordless
  `doas`, **that console password is equivalent to a root password**. Do not give
  the admin's account a password in user-data unless you want that.

### 4. Agent account login (optional)

Stores an existing Claude Code login (the `.credentials.json` that `claude login`
wrote, made on another machine) for a named account in the credential store of
`swaposd`: `/var/lib/swapos/accounts/<account>/`, the daemon's default
`credentials_dir`, so it survives reboots. The wizard uses the same code and checks
as the daemon (`internal/account/creds`, [accounts](accounts.md#credentials)): the
account name is 1 to 32 characters of `a-z`, `0-9`, `_` and `-`; the file must be a
JSON object with a non-empty `claudeAiOauth.accessToken` and at most 64 KiB; the
directory is 0700 and the file 0600, owned by root, and a replaced login is kept as
`.credentials.json.prev`. Only `.credentials.json` is imported. Not stored: the
profile `.claude.json`.

Give the path of the file, or `-` to paste the JSON: one line, or the pretty
printed file, read up to the end of the object. A path is accepted only if it is
absolute and has no `.`, `..` or double slash; no part of it is a symlink; every
directory on it belongs to root or the admin and is not writable by group or
others (a sticky directory such as `/tmp` is fine); and the file is a regular file
that belongs to root or the admin and has no write bit for group or others. If you
type the JSON itself at the path prompt, the wizard refuses, reads the rest of it
away and stops. On a terminal the paste is not echoed: the wizard says when to
paste, and anything typed before that is discarded. If the terminal state cannot be
read or changed, nothing is read. Ctrl-C, hangup and the other terminal signals put
the echo back. Nothing is taken on the command line, and neither the content nor
any part of it is printed or logged, also not in an error.

Before storing, the wizard shows the subscription type and the expiry time of the
access token (never a token) and asks `Store it for account "<name>"? [y/N]`.

A paste that cannot be read stops the wizard, so that the rest of it is
not taken as answers. Delete the source file afterwards. Do not run the same login
on two machines: a token refresh on one logs out the other
([token refresh](accounts.md#token-refresh)).

An account that already has a login asks `Replace it? [y/N]`.

**The account policy.** After the login is stored, the wizard looks for
`/var/lib/swapos/config/accounts.yaml` on the data volume.

- If there is none, it writes a minimal one (mode 0600, directory 0700) that lists
  the account (`name`, `kind: subscription`, see [accounts](accounts.md)) and
  installs it into `/etc/swapos/accounts.yaml` right away.
- If there is one, the wizard does not touch it. It prints the lines to add to
  its `accounts:` list.

You still have to restart `swaposd` (`doas rc-service swaposd restart`), which reads
the file at start. The daemon runs the account pool only if `/etc/swapos/accounts.yaml`
exists, and then the static `account:` of `swaposd.yaml` must be empty.

**Persistence.** `/etc` is rebuilt at every boot
([ADR-0016](adr/0016-volatile-etc-and-root-overlay.md)) and the daemon reads
`accounts.yaml` only from `/etc/swapos/`. So `swapos init apply` (service
`swapos-admin`, which runs before `swaposd`) copies the saved
`config/accounts.yaml` there at every boot, independent of the admin: it runs
also when no admin is saved or setting it up failed, and a failure of one never
undoes the other. The file gets the same checks as `admin.json` (root-owned, not
writable by group or others, no symlink, a regular file of at most 64 KiB) and
must parse with the daemon's own loader (unknown keys and keys that look like
credentials are refused); it is installed as a root-owned 0644 file, like the
others in `/etc/swapos`.

- **User-data wins.** `/etc` is empty at boot, so an existing
  `/etc/swapos/accounts.yaml` came from user-data. It is left alone; the console
  says that the saved policy was not installed. The saved one is used on a boot
  where user-data does not provide the file.
- No saved file: nothing happens.
- A rejected file is not installed. The console shows
  `swapos-admin: FAILED: "the account policy was not installed: ..."` with the
  reason, never the content, and `swapos init apply` exits with status 1.

Edit the saved file as root on the data volume; the change takes effect at the next
boot, or copy it to `/etc/swapos/accounts.yaml` and restart `swaposd`.

### 5. Private network (optional)

Joins this machine to a Tailscale or headscale network with `tailscale up`.
`tailscaled` is enabled in the image and keeps its state on the data volume.

- **Login server**: an `https://` URL of your headscale server, or empty for
  Tailscale's own. A URL with a user name, password, query or fragment, or without
  a host, is refused. Setting up the headscale server is not part of the wizard.
- **Pre-auth key**: typed with echo off on a terminal; if the input is not a
  terminal (a pipe), the line is read as it is. A single-use key that expires
  soon is best. Its characters are `A-Z a-z 0-9 _ . -`, 8 to 256 of them.

The key is written to a temporary file made by the wizard (mode 0600, root, in
`/run`, which is memory), and `tailscale up` gets `--auth-key=file:<path>`. Tailscale
documents that a value starting with `file:` is the path of a file with the key
([`tailscale up`](https://tailscale.com/docs/reference/tailscale-cli/up)). The file is
deleted when the command ends, whatever its result, also after Ctrl-C or a hangup
(they stop `tailscale up` first). Files of this name that an earlier, killed run
left in `/run` are removed at the start (regular files of root only). So the key is never in the
argument list, which other users can read, nor in a message: if `tailscale up`
fails, its output is shown shortened, without control characters and with the key
removed. The command is given
45 seconds (`--timeout`).

## When something is wrong

`swapos init apply` is strict: the data volume's top directory, the config
directory and `admin.json` must belong to root and not be writable by group or
others, no symlinks are followed, unknown fields are rejected and every value is
checked again. If anything is off, it sets up nothing further, leaves no doas rule
and prints the reason on the console:

```
swapos-admin: FAILED: "..."
```

This never stops the boot or `sshd`. On success the console shows the account and
the fingerprints of the keys that were set up, so you can compare them with your
own (`ssh-keygen -lf key.pub`):

```
swapos-admin: ok user=<name> keys=SHA256:...,SHA256:...
```

The saved account policy has its own console lines (see
[the account policy](#4-agent-account-login-optional)): `account policy installed
from the data volume`, `the saved account policy was not installed: ... was
provided at boot`, or the `FAILED` line above with the account policy as the reason.

Other lines are `swapos-admin: warning: ...` (a key that already has options),
`swapos-admin: no admin is configured` and
`swapos-admin: no data volume; nothing to apply`. To fix a broken configuration,
log in with a seed and run `doas swapos init` again.

### A second disk with the same label

The image mounts the data volume by its label, and the saved admin on it gets
root. With two disks labelled `swapos-data`, the boot may mount either one. So
apply sets up the admin only if exactly one block device carries the label and it
is the one mounted at `/var/lib/swapos` (compared by device number). Otherwise, or
if the search fails, the console shows `no admin is set up: ...`, nothing is set
up, and the boot goes on. Detach or relabel the other disk and reboot.

This protects only the admin account. The check does not change which of the two
disks is mounted, so other services may use the wrong one until you remove it. It
also cannot tell a foreign disk from yours when it is the only one with the label.

## Answers on standard input

Every question takes one line, so answers can be piped in. A line counts only if
it ends in a newline, and key input counts only with its closing empty line. For
a machine with one blank disk and nothing configured:

```sh
printf '%s\n' /dev/vdb admin "$(cat ~/.ssh/id_ed25519.pub)" '' |
  ssh alpine@<vm> doas swapos init
```

The two optional steps are answered the same way. Keep secrets out of your own
command lines too (`printf` with a key shows it in the process list of the sending
machine): put the answers in a file and use `ssh ... < answers.txt`.

Which questions appear depends on what is already configured (an existing data
volume asks nothing; an existing admin asks `Replace it? [y/N]`). Check the state
before you script it. The exit status is 0 on success, including skipped steps,
1 on a failure and 2 on wrong usage.
