# Local dev harness

Runs `swaposd` as an ordinary user on any Linux box, with a real Claude login, so you
can walk through the end-to-end checks in [CHECKLIST.md](CHECKLIST.md). No image, no
root, no `sudo`. Everything lives in `dev/.run/` (git-ignored); `dev/down.sh --purge`
removes it.

## Requirements

- Linux (the credential store checks owners and modes, and the daemon uses `SO_PEERCRED`).
- Either Go at least the version on the `go` line of `go.mod`, or Docker (the build then
  uses the official `golang:<major.minor>` image; your uid/gid, repo mounted read-only).
- Claude Code CLI (`claude`) on `PATH`, for `dev/login.sh` and for running jobs.
- Run the scripts as a normal user. They refuse to run as root.

## Safety rule

**Add only a FRESH login made for this harness with `dev/login.sh`. Never copy a
`.credentials.json` that another machine or tool uses.** SwapOS refreshes the tokens of
idle accounts (ADR-0013): every refresh replaces the refresh token, and two refreshers on
one login get it logged out. A fresh `/login` is its own token lineage and does not affect
your other devices.

## Steps

```sh
dev/build.sh            # static swaposd + swapos into dev/.run/bin/
dev/up.sh               # config, directories, starts swaposd in the background
export SWAPOS_SOCKET="$PWD/dev/.run/run/swaposd.sock"
export PATH="$PWD/dev/.run/bin:$PATH"
swapos account ls       # test1 shows "usage unknown (no_token)": no login yet

dev/login.sh test1      # /login in the Claude window that opens, then /exit
dev/down.sh && dev/up.sh   # pick the new login up (see CHECKLIST.md)
swapos account ls
```

`dev/up.sh` prints the two `export` lines. It refuses to start a second daemon.
`dev/down.sh` stops it (SIGTERM, then SIGKILL after 10 s) and keeps the state;
`dev/down.sh --purge` deletes `dev/.run/` after a prompt (`--yes` skips it).

## What is where

| Path | Content |
| --- | --- |
| `dev/swaposd.example.yaml` | template for the daemon config; `up.sh` renders it to `dev/.run/etc/swaposd.yaml` on every start |
| `dev/accounts.example.yaml` | one account `test1`, `refresh: true`, pool enabled; copied to `dev/.run/etc/accounts.yaml` once, then yours to edit |
| `dev/.run/state/` | jobs database, logs, audit logs (`audit/accounts.jsonl`), `accounts-state.json` |
| `dev/.run/creds/<account>/` | the credential store (dirs `0700`, files `0600`) |
| `dev/.run/run/` | the socket and each account's materialised `CLAUDE_CONFIG_DIR` |
| `dev/.run/swaposd.log` | daemon log (JSON lines) |

## Things to know

- `cgroup_root: none`: without root there are no per-job cgroups. A job's agent is not
  killed when swaposd restarts (docs/swaposd.md). Do not restart the daemon while a job
  you care about runs.
- Hooks are delivered per job with `claude --settings` (`hooks.delivery: flag`).
- Usage polling reads the OAuth usage endpoint with the test login's token. It sends no
  billable request (`header_probe` is off). Jobs you submit do use that account's quota.
- Secrets: `login.sh` only copies the two credential files with `cp` and `chmod`; it
  never prints them. Do not paste the contents of `dev/.run/creds` anywhere.
- Paths must be plain (`A-Za-z0-9_./+@:,-`) and the socket path at most 100 bytes;
  `up.sh` checks both.
