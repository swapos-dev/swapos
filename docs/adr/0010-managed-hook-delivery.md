# ADR-0010: Deliver the SwapOS hooks through managed settings on the image

- Status: accepted
- Date: 2026-11-24
- Amends: ADR-0009 rule 7 (adapters own the settings file)

## Context

ADR-0009 renders the SwapOS hooks into JSON that `swaposd` passes to every job as
`claude --settings '<json>'`. That is Claude Code's *flag* settings source. Claude Code merges
settings per key, from weakest to strongest: user, shared project, local project, flag,
managed. A `.claude/settings.json` or `.claude/settings.local.json` in the job's directory can
be written by the agent or shipped in a repo, so it must not be able to remove our hooks. The
first fix pinned `"disableAllHooks": false` in the flag JSON, which beats project and local
files. It does not beat the managed tier, and it leaves one more property to rely on: that
nothing stronger than "flag" ever sets the key.

Claude Code docs, checked 2026-11-24:

- Linux managed settings file: `/etc/claude-code/managed-settings.json` (plus an optional
  `managed-settings.d/`). It outranks every settings file and `--settings`. A symlink is followed.
- `disableAllHooks` set below the managed tier cannot disable managed hooks. Only the managed
  tier can.
- `allowManagedHooksOnly: true` (managed scope only) blocks user, project, local and plugin
  hooks. Managed hooks run. The docs do not say whether hooks from `--settings` still run
  under it, so we must not depend on either answer.
- Managed hooks are ordinary hook entries, so `"command": "/usr/bin/swapos hook pretooluse"`
  works like any other command string.
- Docs warn that a writer of the repo can change a managed file they can write. The file
  protects only as far as the account that runs the agent cannot write it.

## Decision

1. **On the Alpine image the hooks are delivered by a root-owned
   `/etc/claude-code/managed-settings.json`**, mode `0644`, in a root-owned `0755` directory.
   It holds the PreToolUse and PostToolUse entries, `"allowManagedHooksOnly": true` and
   `"disableAllHooks": false`. The image root is read-only at run time (ADR-0008), so the file
   cannot change without a new image.
2. **The file is rendered by the code that renders the flag JSON.** `swaposd
   --print-managed-settings` prints it from the same hook table, and the image build writes the
   output. The hook commands cannot drift between the two delivery modes.
3. **New config key `hooks.delivery`: `flag` (default) or `managed`.** The image config sets
   `managed`. A new key does not override the default for existing installs.
   - `flag`: unchanged. `swaposd` passes `--settings` as in ADR-0009. This is the only mode that
     works on a host where we do not own `/etc` (a developer laptop, a non-image server). Its
     limit is documented: it resists project and local settings, not a managed policy.
   - `managed`: `swaposd` passes **no** hook `--settings`, so a hook cannot run twice or be
     blocked by `allowManagedHooksOnly` in an unknown way. Instead it **verifies the file at
     start** and refuses to start when the check fails: file readable and valid JSON; owned by
     root and not writable by group or others, same for its directory; `allowManagedHooksOnly`
     is true; `disableAllHooks` is not true; the `hooks` section equals what the current
     config would render. A job that silently runs without a policy gate is worse than a daemon
     that does not start.
4. **The image must also contain the `swapos` binary** at `/usr/bin/swapos`, because the hook
   commands call it. The earlier image installed only `swaposd`.
5. **Not chosen:** auto-detecting the file (a missing file would silently downgrade to no
   hooks) and `managed-settings.d/` drop-ins (more files to verify, no gain for one policy).

## Consequences

- A job cannot turn the hooks off through any settings file it can write, nor by
  `disableAllHooks`. Hooks in the job's project and in the user's settings no longer run on the
  image (that is what `allowManagedHooksOnly` means). Operators who want extra hooks on the image
  add them to the managed file in the image build.
- `/goal` cannot run on the image while `allowManagedHooksOnly` is set (Claude Code limit).
- Changing the hook set means rebuilding the image; `swaposd` refuses to start on a stale file
  after an upgrade of the binary that changes the hooks. That is intended.
- Residual risk: a job that runs as root, or a root-writable `/etc` (a writable root remount),
  can still replace the file. The sandbox (unprivileged user, read-only mounts) is what
  contains that, as `docs/policies.md` already says.
