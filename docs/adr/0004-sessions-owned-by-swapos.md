# ADR-0004: Sessions belong to SwapOS, not to an account

- Status: accepted (spike passed 2026-11-23)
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
