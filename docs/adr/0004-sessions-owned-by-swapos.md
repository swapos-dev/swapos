# ADR-0004: Sessions belong to SwapOS, not to an account

- Status: accepted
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

- Needs a spike first: confirm that resuming a session under a different account
  works for the current Claude Code version, and which files besides `projects/`
  must be shared or kept apart.
- Multi-subscription pooling is opt-in and off by default (provider terms).
