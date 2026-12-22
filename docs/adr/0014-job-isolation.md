# ADR-0014: Job isolation — an unprivileged job user and a job socket

- Status: accepted
- Date: 2026-11-25
- Amends: ADR-0004 (session store owner), ADR-0006 (process ownership),
  ADR-0013 (run copy owner and lock paths), docs/api.md (peer rule)

## Context

`swaposd` runs agent jobs (Claude Code and every tool it starts) as its own uid. On
the appliance that uid is root, so a job can do anything the daemon can:

- call every API route: the peer rule accepts the daemon uid or root
  (`internal/api/peer.go`), so a job can drain, unlimit or switch accounts, kill or
  retry other jobs and submit jobs without limits;
- read the credential store (every account's OAuth tokens), the job database and
  other jobs' logs and output stores;
- leave its cgroup, signal the daemon, rewrite policy files.

Filtering API routes alone does not help while the job shares the daemon's uid:
files and processes are reachable without the API. The uid has to be separated
first and the API second (SWAPOS-66, found in the SWAPOS-19 security review).
The design was checked by a second-opinion review on 2026-11-25; its findings are
folded in below.

## Decision

### 1. Jobs run as an unprivileged job user

- Daemon setting `job_user` (name or uid; image default `swapos-job`). When the
  daemon runs as root and `job_user` is set, every agent process tree starts with
  that uid/gid, supplementary groups cleared, and `no_new_privs` set (Go's
  `SysProcAttr` has no field for it: a re-exec helper `swapos __exec` sets
  `prctl(PR_SET_NO_NEW_PRIVS)` and then `execve`s the agent; a test checks
  `NoNewPrivs: 1` in `/proc/<pid>/status`).
- A job is started directly into its cgroup (`CLONE_INTO_CGROUP`, Linux ≥ 5.7).
  With `job_user` set and no `CLONE_INTO_CGROUP`, the job is refused: moving the
  pid after start leaves a window in which a fork escapes the cgroup.
- When the daemon is not root (dev harness, a user's own machine) jobs run as the
  daemon uid as before, and the daemon logs one warning at start:
  `jobs share the daemon uid: no isolation`. `job_user` set while not root is a
  config error.
- The daemon refuses to start when `claude_binary` or `swapos_binary` (or a
  directory above them) is writable by the job user.
- v1 has **one shared job user**. See Consequences for what that leaves open.

### 2. Files

Every job gets its own directories, created by the daemon (job uid, 0700), removed
when the job ends unless noted:

| Path | Owner | Notes |
| --- | --- | --- |
| credential store `/var/lib/swapos/accounts` | root 0700 | never reachable by jobs |
| accounts run dir `<accounts_run_dir>` | root 0711 | |
| `<accounts_run_dir>/<account>/` while a job of that account runs | job uid 0700 | holds `config/` (the `CLAUDE_CONFIG_DIR`) and Claude Code's sibling lock dirs (ADR-0013 lock paths become `<account>/config/.oauth_refresh.lock` and `<account>/config.lock`) |
| same, when no job of the account runs | root 0700 | after the last job's cgroup is empty: Sync credentials back, then delete the run copy; it is materialized again for the next job |
| session store (shared `projects/` and `file-history/`) | job uid 0700 | amends ADR-0004 ("root-only"); session lock files move to a root-only `<state_dir>/locks` |
| job HOME `<job_home_root>/<job-id>` | job uid 0700 | fresh per job: no shell rc, git or npm config survives into the next job |
| job state dir `<job_state_dir>/<job-id>` | job uid 0700 | `SWAPOS_STATE_DIR` for hooks: context guard state, handoff, audit fallback |
| job logs | root 0700 | the daemon opens stdout/stderr and passes them as fds |
| state dir, job DB, audit logs, policy files, managed settings | root | read-only where hooks need to read |
| job working directory | must be owned by the job uid | checked at submit on the symlink-resolved path and on its git common dir, else 400; existing root-owned worktrees must be chowned |

The Materializer accepts credential files owned by the daemon uid or, while a job
runs, the job uid. An unexpected owner or mode on credentials blocks `Remove` and
raises an alert. It never counts as "safe to delete": a refreshed token that is
lost revokes the login (ADR-0013).

**Every daemon operation in a job-writable place goes through `os.Root`** (mkdir,
symlink, chmod, chown, open, remove) or opens with `O_NOFOLLOW`, regular files
only, size-capped. Never chmod or chown by path. A job-writable file is untrusted
input. This covers the run copy and its Sync, the session store links
(`internal/agent/claude/runtime_store.go`), transcripts, handoff files, context
guard state, the audit fallback and the output store.

### 3. Environment

Agent processes get an allowlisted environment, not the daemon's: `PATH`, `HOME`
(the job HOME), `LANG`/`LC_*`, `TERM`, `TZ`, `CLAUDE_CONFIG_DIR`,
`DISABLE_AUTOUPDATER=1`, the `SWAPOS_*` values the hooks need (job socket, job
state dir, context thresholds) and the variables from the job spec. Child jobs
submitted over the job socket may not set `SWAPOS_*`, `CLAUDE_CONFIG_DIR`, `HOME`,
`PATH` or `LD_*`.

### 4. Policy cannot be loosened from inside a job

A hook running as the job user ignores `SWAPOS_POLICY_PATH` and loads the user
policy layer only from a root-owned directory the job cannot write. The job's HOME
and the project directory are untrusted layers (they can only add restrictions,
as for the project layer today).

### 5. Transcript events stay with their job

A limit event read from a job's transcript suspends that job only. Marking the
account limited for everyone needs the usage endpoint (ADR-0012) to confirm it;
`resetsAt` from a transcript is capped at 7 days. The probe opens transcripts
non-blocking, `O_NOFOLLOW`, regular files only, with a size cap.

### 6. A job socket with a small route set

- Second listener `job_socket`, default `/run/swapos/job/job.sock`; directory
  root:swapos-job 0750, socket 0660; `/run/swapos` itself 0711. It accepts the job
  uid and root, and never grants admin routes based on uid. The admin socket
  rejects the job uid. Jobs get `SWAPOS_SOCKET` pointing to the job socket.
- **Caller identity comes from the peer's cgroup**, resolved once per connection at
  accept. Take a pidfd for the peer (`SO_PEERPIDFD` on Linux ≥ 6.5, else
  `pidfd_open(SO_PEERCRED.pid)` at once). Read `/proc/<pid>/cgroup`, use only the
  `0::` line, and match it exactly to `<cgroup_root>/<job-id>`. Then check that the
  pidfd is still alive. A peer that is gone, or in no job cgroup, gets health only.
  The caller never sends its job id.
- Routes:

  | Route | Rule |
  | --- | --- |
  | `GET /v1/health` | always |
  | `POST /v1/audit` | the daemon sets the record's job id; records are marked as coming from a job |
  | `GET /v1/jobs/{id}`, `/events`, `/tree` | only the caller's job and its descendants |
  | `POST /v1/jobs` | child jobs only: parent forced to the caller, working dir inside the caller's (resolved paths), account and policy inherited, `max_runtime`, cgroup limits and priority ≤ the parent's, environment rule of §3, depth ≤ 4, ≤ 16 non-final children per job and ≤ 64 per tree, ≤ 10 submits per minute per tree |
  | `POST /v1/jobs/{id}/kill` | only descendants of the caller |
  | everything else (accounts, retry, switch, pause/resume, audit read, policy test) | 403 |

- Without cgroups the caller cannot be identified: the job socket serves only health
  and audit, and `swapos job submit` from inside a job fails with a clear error.
- The daemon imports `<job_state_dir>/<job-id>/audit/policy-fallback.jsonl` when
  the job ends, as records marked `unverified`.

### 7. cgroups and the image

The daemon's tree lives under `/sys/fs/cgroup/swapos` (SWAPOS-72). Job cgroups are
owned by root and never delegated or chowned, so a job cannot leave its cgroup or
change its limits. The image sets `kernel.yama.ptrace_scope=1`.

## Consequences

- An agent can no longer change accounts or touch other jobs through the API, read
  the credential store, rewrite policy or plant code for later jobs in a shared
  HOME.
- **Left open in v1 (one shared job user):** concurrent jobs can read each other's
  files and run copies, so a job can read the token of any account that has a job
  running at the same time, and can signal other jobs. `ptrace_scope=1` blocks
  reading their memory. Per-account or per-job users, or job containers (ADR-0006),
  are the follow-up.
- Non-root installs and the dev harness keep working without isolation and say so.
- New settings: `job_user`, `job_socket`, `job_home_root`, `job_state_dir`. The image
  creates `swapos-job`. `job_user` requires Linux ≥ 5.7 with cgroup v2.
- Implementation order: daemon side (job user, files, environment, policy,
  transcript), then the job socket, then the image.

## Alternatives

- **Job socket only, same uid:** blocks the API but not files or signals. Rejected.
- **Per-job random token in the environment, one socket:** the same uid can read it
  from `/proc/<pid>/environ`. Rejected.
- **Per-job socket passed as fd or bind-mounted:** needs mount namespaces to keep it
  from other jobs of the same uid. Deferred with per-job sandboxes.
- **Per-job private copy of the account config dir:** concurrent jobs of one account
  would each refresh the same login, and ADR-0013's replay rule would revoke it.
  Rejected.
- **Per-account job users:** stops cross-account token reads; more users and file
  juggling. Deferred.

## Addendum (2026-12-22, accepted): hardening follow-ups

- **Start refusal.** `swaposd` with `job_user` refuses to start when a parent directory of
  `session_store` is writable by the job user, or by group or others (sticky directories
  excepted). Before, only the store itself was fixed up.
- **`~` in policy job mode** (amends §4). It is the job's own HOME as the daemon set it, not the
  passwd home of the job user. The daemon writes it to `/run/swapos/job-home/<job-id>` (root-owned,
  closed to the job user); the hook finds the job id from its own cgroup and never reads the job's
  environment. Without a trusted record `~` is the passwd home, as before.
- **Opening untrusted paths** (refines §2). `os.Root` with `O_NOFOLLOW` still follows links that
  stay inside the root, so paths in job-writable places are opened one component at a time, without
  blocking, with the file type checked on the descriptor.
- **Run copy left by a job.** A job-owned run copy that no lease holds is adopted by the next
  account pick for that job (it is still read as untrusted input) instead of failing as insecure.
