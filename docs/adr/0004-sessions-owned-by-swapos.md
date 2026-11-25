# ADR-0004: Sessions belong to SwapOS, not to an account

- Status: accepted (spike passed 2026-11-23); amended by ADR-0014 (store owner)
- Date: 2026-11-23

## Context

The core feature is that agent work continues when an account hits its usage
limit: another account resumes the same session and stopped sub-agents restart.
Claude Code keeps transcripts per config directory, so by default a session is
tied to the account that started it.

## Decision

- One transcript store per host (`/var/lib/swapos/sessions/<project>/`). Each
  account gets its own config directory (credentials only, materialised in tmpfs
  from OpenBao) whose `projects/` links to the shared store, so any account can
  resume any session.
- `swaposd` keeps a task ledger per session from hook events (steps done, files
  changed, commits, next step). The continuation prompt is built from the ledger,
  not from the model's memory.
- Account choice is a pluggable strategy: `best`, `next-available`,
  `weekly-first`, `fill-first`, `cost-aware`, with per-project pinning and a
  per-account concurrency cap (default 3).

## Consequences

- Multi-subscription pooling is opt-in and off by default (provider terms).
- `swaposd` must hold a per-session lock: two accounts must never resume the same
  session at the same time (both would append to one transcript).
- Transcripts carry account identity (`accountUuid`, `organizationUuid`,
  `userEmail`), so the shared store is sensitive data: root-only permissions,
  excluded from memory ingestion and from anything published.

## Spike result (2026-11-23, Claude Code 2.1.326)

Two different claude.ai Pro accounts, each with its own `CLAUDE_CONFIG_DIR`,
`claude -p --model haiku`:

| Step | Result |
| --- | --- |
| Session started under account B; `--resume <id>` under account A with no transcript in A's dir | `No conversation found with session ID` |
| Transcript file copied into A's `projects/<slug>/`, resumed under A | Works: same session id, full context (A recalled B's codeword) |
| Each account keeps its own copy and both resume | The copies **diverge** into two histories with the same id: copying is not enough |
| `projects/<slug>` in both config dirs is a symlink to one store directory; B resumes, then A resumes | Works in both directions: one file, same id, each account sees the other's turns |

Findings that change the design:

1. Share at directory level (symlink the project directory or the whole
   `projects/`), never copy files.
2. The per-project directory also holds `memory/` (Claude Code auto-memory); with
   a shared store it becomes shared between accounts too, which is what we want.
3. `auth status` reports `projectsDirectory` separately from `configDirectory`,
   but no CLI flag or documented env var to set it was found; the symlink is the
   working mechanism for now.
4. Not covered yet: `file-history` (checkpoints/rewind), `todos`,
   `shell-snapshots` and `session-env` stay per account; a real limit-hit in the
   middle of a tool call; sub-agent transcripts. Follow-up spike before P1.
   (Done: see Spike 2 below.)

## Spike 2 result (2026-11-24, Claude Code 2.1.326)

Same setup as spike 1: two accounts, two `CLAUDE_CONFIG_DIR`s, `projects/<slug>`
symlinked to one store, `claude -p --model haiku`. Limit behaviour was taken from
the existing transcripts of both accounts (177 limit events, versions 2.1.32x).

### Per-account state outside `projects/`

| Path in the config dir | What it holds | Shared today? | Decision |
| --- | --- | --- | --- |
| `file-history/<session-id>/<hash>@vN` | pre-edit file backups for checkpoints/rewind; written on `Edit` of an existing file (not on `Write` of a new file) | No: after a switch the new account starts its own directory | Symlink `file-history/<session-id>` to `store/file-history/<session-id>` per session. Tested: account B continued A's numbering (`@v2` → `@v3`) in the shared directory |
| `session-env/<session-id>/` | env written by `SessionStart` hooks; empty without such hooks | No | Leave per account; `swaposd` sets job env itself |
| `shell-snapshots/snapshot-*.sh` | the user's shell functions/aliases captured per process, not per session | No | Leave per account; regenerated on start |
| `sessions/<pid>.json` (+ `.key`) | live-process registry (pid, sessionId, status, socket) | No | Never share; `swaposd` can read it to map pid ↔ session |
| `todos/` | not present in 2.1.326 (task state is in the transcript) | — | Nothing to do |

### Usage limit in the middle of a tool call

- The limit is enforced on the **API request**, never inside a running tool. In
  every recorded case the last real entry before the limit was a finished
  `tool_result` or a user message; there was never a dangling `tool_use`. A tool
  that is running when the window fills finishes; the next request is refused.
- The refusal is written to the transcript as a synthetic assistant entry,
  machine-readable, so the probe must parse fields, not the text:
  `isApiErrorMessage: true`, `error: "rate_limit"`, `apiError: "usage_limit_reached"`,
  `apiErrorStatus: 429`, `message.model: "<synthetic>"`, and
  `quotaLimits` / `apiErrorParams.rate_limit_info` with `status: "rejected"`,
  `resetsAt` (Unix seconds) and `rateLimitType` (`five_hour`, weekly types).
  The human text ("You've hit your 5-hour limit · resets …") is only a fallback.

### Process killed in the middle of a tool call (crash, OOM, our restart)

- `SIGKILL` of the `claude` process while a Bash tool ran: the tool's shell had
  its own process group and was reparented to init; **the tool kept running**
  and kept writing files after `claude` died.
- The transcript ended with a `tool_use` and no `tool_result`.
- On `--resume` (from the other account) Claude Code inserted a synthetic
  `tool_result` "[Tool call interrupted: the session ended before this call's
  result was recorded …]", and the model then **ran the same tool again**.

Consequences for the runtime (ADR-0006):

1. Kill a job by its **cgroup** (`cgroup.kill`), never by pid or process group;
   otherwise an orphaned tool keeps running beside the resumed one.
2. Restart = kill cgroup → wait until `cgroup.procs` is empty → resume.
3. A resumed session may repeat the interrupted tool call. The resume prompt
   tells the agent which call was interrupted and asks it to check effects
   before repeating; non-idempotent work (deploys, migrations) stays behind
   approvals anyway.

### Sub-agent transcripts

- Stored inside the parent's session directory in the project store:
  `projects/<slug>/<session-id>/subagents/agent-<id>.jsonl` plus
  `agent-<id>.meta.json` (`agentType`, `toolUseId` of the parent's call,
  `spawnDepth`, `finished`) and `agent-<id>.prefix.json`.
  So they are shared across accounts by the same symlink, with nothing extra.
- After a cross-account `--resume` the parent knew what its sub-agent returned
  (the result is in the parent's own `tool_result`).
- A sub-agent that hits a limit is not resumed: its transcript ends with the
  limit entry (32 of 48 recorded cases ended there) and a foreground parent
  receives an `is_error` `tool_result` "Agent terminated early due to an API
  error: You've hit your session limit …". The parent itself is usually limited
  by the same account a moment later.
  SwapOS therefore treats a sub-agent as part of its parent job: the probe reads
  `subagents/*.jsonl` for progress, and on resume after a limit the parent is told
  which sub-agents ended early (from `meta.json` + the error result) so it
  re-launches them. Sub-agents are not separate jobs in v1.
