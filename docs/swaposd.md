# swaposd

`swaposd` is the SwapOS daemon. It owns the job store, ticks the supervisor
(ADR-0006), serves the control API on a unix socket (`docs/api.md`) and runs Claude Code
jobs with the SwapOS hooks installed. The image runs it with no arguments.

```
swaposd [--config PATH] [--check-config] [--version]
```

- `--config PATH`: YAML config, default `/etc/swapos/swaposd.yaml`. A missing *default* file is
  fine (every value is its default). A missing file given with `--config`, an unknown key or an
  invalid value is a startup error (exit 1).
- `--check-config`: load and validate the config, print the effective values as YAML, exit 0
  (valid) or 1 (invalid, message on stderr). Starts nothing. The config holds no secrets.
- Logs are JSON lines on stderr. The first line is always `{"msg":"starting","version":…,"commit":…}`;
  the image smoke test waits for it.

## Config reference

All keys are optional. Durations are Go durations (`30s`, `10m`). Unknown keys are rejected.

| Key | Default | Meaning |
| --- | --- | --- |
| `state_dir` | `/var/lib/swapos` as root, else `$XDG_STATE_HOME/swapos`, else `~/.local/state/swapos` | jobs database, handoffs, output store; mode `0700` |
| `socket` | `/run/swapos/swaposd.sock` as root, else see `docs/api.md` | API socket |
| `tick` | `30s` | supervisor tick interval |
| `claude_binary` | `claude` | the Claude Code CLI (looked up on `PATH` if not a path) |
| `swapos_binary` | `swapos` next to `swaposd`, else `swapos` on `PATH` | used in the hook commands; only `A-Za-z0-9_./+@:,-` allowed, no `=` and no leading `-` (it ends up in a shell command), so no spaces, shell characters or `NAME=value` |
| `session_store` | `<state_dir>/sessions` | shared session store (ADR-0004) |
| `logs_dir` | `<state_dir>/logs` | per-job `stdout.jsonl` and `stderr.log` |
| `cgroup_root` | auto | per-job cgroups below this directory. Empty = `/sys/fs/cgroup/swapos` if it exists and is writable, else cgroups are off. `none` = off. |
| `account.name`, `account.config_dir` | empty | the one static account (`CLAUDE_CONFIG_DIR`); both or neither. Must be empty when `accounts_file` exists. |
| `accounts_file` | `/etc/swapos/accounts.yaml` | the account policy (`docs/accounts.md`). If the file exists swaposd runs the account pool; if not, the static `account` above is used (unchanged behaviour) |
| `credentials_dir` | `/var/lib/swapos/accounts` | the credential store, `<dir>/<account>/.credentials.json` and `.claude.json` (owner-only; `docs/accounts.md`, "Credentials") |
| `accounts_run_dir` | `/run/swapos/accounts` | where each account's `CLAUDE_CONFIG_DIR` is materialised, one directory per account |
| `require_tmpfs` | `false` | refuse a run dir that is not on tmpfs (the image sets it) |
| `usage.endpoint` | `true` | poll the OAuth usage endpoint with each account's token (ADR-0012) |
| `usage.header_probe` | `false` | also send a 1-token request to read the rate-limit headers; **spends quota** |
| `usage.header_probe_model` | `claude-haiku-5-5` | the model of that request |
| `stall_after`, `tool_timeout`, `max_runtime`, `reset_margin`, `handoff_grace` | `0` = supervisor default (10m, 30m, 4h, 2m, 10m) | timers of ADR-0006 |
| `max_reconcile_restarts` | `0` = 5 | restarts by reconcile (daemon restart or reboot) without progress in between before the job fails as a crash loop; they do not count toward `MaxRestarts` |
| `context_soft`, `context_hard` | `0` = default (0.70, 0.90) | fractions of the model window (`docs/context-guard.md`); also exported to the hooks as `SWAPOS_CONTEXT_SOFT` / `SWAPOS_CONTEXT_HARD` |
| `context_windows` | none | map of exact model id to window in tokens |
| `hooks.delivery` | `flag` | how the hooks reach Claude Code: `flag` = `claude --settings` per job; `managed` = a root-owned managed settings file (ADR-0010). See "Hooks installed for jobs". The image sets `managed`. |
| `managed_settings` | `/etc/claude-code/managed-settings.json` | the file checked when `hooks.delivery` is `managed` |
| `hooks.policy` | `true` | install the PreToolUse policy gate (`docs/policies.md`) |
| `hooks.outstore`, `hooks.ctxguard` | `true`, `true` | install the PostToolUse handlers (`docs/output-sandbox.md`, `docs/context-guard.md`). Both run inside one `swapos hook posttooluse` command and cannot be switched separately: set both or neither, a mix is refused. |

Paths must be absolute.

Example:

```yaml
account:
  name: main
  config_dir: /var/lib/swapos/accounts/main
stall_after: 15m
```

### Static account or account pool

Which one runs is decided at start by one fact: does `accounts_file` exist?

- **No** (the default on a fresh host): the single static `account:` is used for every job, as
  before. Without it, queued jobs wait. The account routes of the API answer `501`.
- **Yes**: the account pool runs (`docs/accounts.md`, "The pool in swaposd"). `account:` must be
  empty; if both are set the daemon refuses to start and the message names `accounts_file` and
  the static account. At start it loads `accounts_file` (an invalid file stops the start),
  prepares a config dir under `accounts_run_dir` for every account that has none yet (an account
  without credentials only logs a warning; its usage stays unknown), and starts the usage poller
  for the life of the daemon. With `usage.endpoint` and `usage.header_probe` both off there is no
  poller loop; usage then comes from limit events only, and `swapos account ls --refresh`
  answers `501`.

```yaml
# swaposd.yaml, pool mode: no account: block
accounts_file: /etc/swapos/accounts.yaml
credentials_dir: /var/lib/swapos/accounts
accounts_run_dir: /run/swapos/accounts
usage:
  endpoint: true
  header_probe: false
```

`usage.*` is a property of this daemon (which requests it sends), so it lives here and not in
`accounts.yaml`.

## Files and modes

| Path | Mode | Content |
| --- | --- | --- |
| `<state_dir>/` | `0700` | everything below |
| `<state_dir>/jobs.db` | | jobs, events, run specs (SQLite) |
| `<state_dir>/sessions/` | `0700` | shared Claude session store, `locks/` per session |
| `<state_dir>/accounts-state.json` | `0600` | pool mode: drains and `expires_at` overrides set with `swapos account` (`docs/accounts.md`) |
| `<state_dir>/audit/accounts.jsonl` | `0600` | pool mode: one line per call of a mutating account route, with the peer's uid and pid (`docs/accounts.md`) |
| `<state_dir>/logs/<job>/` | dirs `0700`, files `0600` | agent stdout (stream JSON, contains account details) and stderr |
| `<state_dir>/handoff/` | | agent-written handoffs (context guard) |
| `<state_dir>/audit/` | dir `0700`, files `0600` | policy audit log: `policy.jsonl` (written by the daemon), `policy-fallback.jsonl` (written by hooks while the daemon was unreachable); see `docs/policies.md` |
| socket | `0600`, directory `0700` | the API |

If the audit log cannot be opened (for example a symlink sits at `policy.jsonl`), the daemon logs
`audit log disabled` and keeps running; `/v1/audit` then answers `501` and the hooks write their
fallback file.

## Start, stop, restart

Start: create the directories, open the store, build the runtime, **reconcile once**, open the
socket, then tick every `tick`.

- Reconcile looks at every job that was running, stalled or overrun. If its process is gone
  (including every job after a daemon restart: the new daemon has no process records) the job
  is **restarted** from its session: the old process tree is killed through its cgroup, then
  `claude --resume` runs. Without cgroups an orphaned agent from the previous daemon is **not**
  killed (the session lock is released when the old daemon dies), so it can keep running beside
  the resumed one. Keep cgroups enabled on any host where the daemon can be restarted while jobs
  run. These reconcile restarts do not count toward `MaxRestarts`; after
  `max_reconcile_restarts` of them without progress in between the job fails as a crash loop.
- A tick error is logged and never fatal; a panic in a tick is logged and recovered. With no
  account configured (or, in pool mode, none eligible), queued jobs stay queued and the daemon
  logs one warning at most every 10 minutes; in pool mode it adds the time an account is
  expected to be free when that is known.
- A job whose agent exits with status 0 and leaves nothing running becomes `done`. Any other
  exit (or a vanished process) is treated as a crash and the job is restarted, at most
  `MaxRestarts` (3) times, the same cap as for stalls. After that the job is `failed` with the
  reason "agent exited non-zero N times".

Stop (SIGINT/SIGTERM): stop ticking, shut the API down (5 s), close the store, remove the
socket. Running jobs are **not** stopped by the daemon; whether their processes survive is up
to the service manager (cgroup, process group). After the next start reconcile restarts them
as above.

## Hooks installed for jobs

The hooks are the same in both delivery modes (`hooks.delivery`, ADR-0010):

```json
{"hooks":{
  "PreToolUse":  [{"matcher":"*","hooks":[{"type":"command","command":"<swapos_binary> hook pretooluse"}]}],
  "PostToolUse": [{"matcher":"*","hooks":[{"type":"command","command":"<swapos_binary> hook posttooluse"}]}]
}}
```

`PreToolUse` is present when `hooks.policy` is on, `PostToolUse` when the post hooks are on (the
output sandbox looks at Bash results itself).

### `managed` — the image (recommended)

The Alpine image ships a root-owned `/etc/claude-code/managed-settings.json` (mode `0644`, in a
`0755` root-owned directory, on the read-only root). It holds the hooks above plus
`"allowManagedHooksOnly": true`. Claude Code reads managed settings above every user, project,
local and `--settings` source, and `disableAllHooks` set anywhere else cannot disable managed
hooks. A job cannot switch the hooks off by writing `.claude/settings*.json`.

- In this mode `swaposd` passes **no** hook `--settings` to `claude`.
- At every start `swaposd` checks the file and **refuses to start** if it is missing or invalid,
  not owned by root, writable by group or others (also its directory), lacks
  `allowManagedHooksOnly: true`, sets `disableAllHooks: true`, or its `hooks` differ from the
  configured ones (for example after changing `hooks.*` or `swapos_binary`). `swaposd
  --check-config` runs the same check.
- The image build renders the file with `swaposd --print-managed-settings`, so it always matches
  the daemon's hook table. Changing the hook set means rebuilding the image.
- Side effects of `allowManagedHooksOnly`: hooks from the job's project and from the user's
  settings no longer run on the image, and Claude Code's `/goal` command is unavailable.

### `flag` — hosts where SwapOS does not own `/etc` (default)

Every job runs `claude --settings '<json>'`, where the JSON is the hooks above plus
`"disableAllHooks": false`. Claude Code merges settings by key, and a `.claude/settings.json` or
`.claude/settings.local.json` in the job's directory (written by the agent, or shipped in a repo)
could otherwise set `"disableAllHooks": true` and switch the policy hook off. `--settings` ranks
above project and local settings, so pinning the key to `false` closes that. Claude Code merges
the hooks with the user's and project's own.

This mode does **not** resist a managed-settings policy on the host that sets
`disableAllHooks`, nor anything that edits the user's own `claude` config outside the job. To get
the stronger guarantee on a non-image host, install the file yourself and set
`hooks.delivery: managed`:

```sh
sudo install -d -m 0755 -o root -g root /etc/claude-code
swaposd --print-managed-settings | sudo tee /etc/claude-code/managed-settings.json >/dev/null
sudo chmod 0644 /etc/claude-code/managed-settings.json
```

The agent's environment gets `SWAPOS_STATE_DIR` and `SWAPOS_SOCKET`, so
the hooks and any `swapos job …` call made by the agent use this daemon's state and socket.

## Not wired yet

- Account pool and automatic switching: SWAPOS-18 (ADR-0005). One static account only.
- Delivery of job events to the parent session: SWAPOS-24. Events are stored, shown in the
  parent's timeline and logged (`job event`), not pushed to the parent.
- Sub-agent re-launch hints on resume and the memory pre-fetch for handoffs (SWAPOS-40).
