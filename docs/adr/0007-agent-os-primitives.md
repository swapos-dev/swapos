# ADR-0007: Agent OS primitives — memory manager, drivers, signals, IPC

- Status: accepted
- Date: 2026-11-23

## Context

SwapOS is an operating-system layer for agents on top of a Linux base image (ADR-0003, now ADR-0008). Mapping
the classic OS components onto it:

| OS component | SwapOS | Covered by |
| --- | --- | --- |
| Kernel, bootloader, hardware drivers, low-level FS, physical memory | Alpine or Debian base | ADR-0008 (not ours to build) |
| Process scheduler / supervisor | `swaposd` jobs, cgroup per job, timers | ADR-0006 |
| CPU-time quotas | account pool and switching policy | ADR-0005 |
| Init / service manager | OpenRC or systemd + `swaposd` | ADR-0006, ADR-0008 |
| Persistent storage | shared `projects/` session store, Forgejo | ADR-0004 |
| Security / access control | OpenBao, policy hook (`allow / deny / ask`) | ADR-0002, ARCHITECTURE §10 |
| Package manager | signed skill/MCP/app packages with manifests | ARCHITECTURE §10 |
| Networking | headscale / tailscale | ARCHITECTURE §2 |
| Shell / UI / syscall API | CLI, TUI, web UI, REST + MCP | ADR-0001, ARCHITECTURE §11 |
| Accounting / logs | usage ledger, VictoriaMetrics/Logs | ARCHITECTURE §12 |

Four primitives that every agent setup ends up re-inventing are not designed yet:

1. **Memory management.** The context window is RAM, long-term memory (Qdrant) is
   disk. Today compaction, handoff and "remember this" are ad hoc: agents forget to
   store, or retrieve the wrong things. §6.4 (context guard) covers only the
   overflow case.
2. **Device drivers.** MCP servers are the agent's devices. On the reference setup
   connectors appear under changing UUID prefixes per account, identical tool
   descriptions make the right server a guess, and a dead connector is noticed
   only when a call fails.
3. **Signals / interrupts.** Hooks, limit messages, stalls and approvals are
   events with no common shape; each consumer parses its own.
4. **IPC.** Sessions talk through free-text markers (`QUESTION:`, `NEEDS APPROVAL:`,
   `LIMIT:`) in reports. Missing or misspelled markers are lost.

## Decision

### 1. Memory manager (`swaposd mem`)

Treat context as a managed resource with explicit tiers:

| Tier | Analogy | Content | Owner |
| --- | --- | --- | --- |
| L0 working set | registers/RAM | current turn, active task, open files | agent |
| L1 session | page cache | transcript, ledger (ADR-0004) | session store |
| L2 project memory | swap / disk | decisions, lessons, context per project | Qdrant collection per project |
| L3 docs | filesystem | ADRs, specs, indexed docs | Qdrant `docs` collection |

- **Page-in (on session start and on task switch):** `swaposd` injects the ledger,
  the top-k L2 hits for the task (ticket id, module, `decision <topic>`) and the
  active skills. This makes the "search memory first" rule a mechanism, not a
  prompt.
- **Page-out (write-back):** on job events `done`, `failed`, a user preference or a
  decision marker, the supervisor asks the agent for one memory record (what, why,
  where, date) and stores it with metadata `{project, type, module, date, tags}`.
  If the agent does not answer, the event is kept in the ledger and flagged for
  review instead of being lost.
- **Eviction:** extends §6.4: at the soft threshold, summarise L0 into a handoff and
  write it to L1; the fresh session pages in from L1+L2.
- **Hygiene:** a periodic job finds duplicate and contradicting records and proposes
  merges; nothing is deleted without approval.
- **Isolation:** one collection per project; secrets and end-user personal data are
  rejected by a filter before any write (same rule as the secret scanner).

### 2. Driver model for MCP servers

Every MCP server is a **driver** registered with `swaposd`:

- **Manifest** (part of the §10 package): stable id (`memory.acme`, `docs`,
  `tracker.plane.acme`), capability class (`memory`, `docs`, `tracker`,
  `library-docs`, `web`, `browser`, …), the collection or workspace it serves,
  transport, auth reference (OpenBao path, never the secret).
- **Stable names:** agents address drivers by id; the adapter maps an id to
  whatever per-account name the provider gives it (UUID prefixes, `claude_ai_*`).
  Switching accounts (ADR-0005) no longer changes which tool to call.
- **Health:** `swaposd` probes each driver (list tools + a cheap read) on start and
  every 5 min; state `up | degraded | down`. A job that needs a `down` driver is
  told so at start, with the fallback the manifest names.
- **Least privilege:** a job gets only the drivers its playbook step declares, and
  per driver only read or read/write. A delegate gets read-only drivers by default.
- `swapos driver ls|probe|enable|disable`.

### 3. Signals (event bus)

One typed event format for everything that interrupts or informs a job:

```json
{"type": "limit.hit", "job": "j_123", "source": "stream", "ts": "...",
 "data": {"account": "a2", "resets_at": "..."}}
```

- Types (initial): `limit.hit`, `limit.reset`, `job.done|failed|stalled|overrun`,
  `tool.pre|post`, `approval.requested|granted|denied`, `driver.down|up`,
  `context.soft|hard`, `host.low_disk|low_mem`.
- Producers: stream parser, hooks, supervisor timers, driver health, resource
  monitor. Consumers: supervisor (ADR-0006), parent jobs, UI, notification channel.
- Stored in SQLite with the jobs (replayable), exported to VictoriaLogs.
- Hooks become thin: they forward a signal to `swaposd` and apply its answer.

### 4. IPC between jobs

Replace free-text markers with a structured message channel:

- Message kinds: `question`, `approval_request`, `report`, `limit`, `info`.
- A child sends through an MCP tool (`ipc_send`) or, as a fallback, a fenced
  ```` ```swapos-msg ```` block in its final output that `swaposd` parses.
- `swaposd` routes to the parent job (ADR-0006 §5: running → next turn, idle →
  resume, human → UI/CLI).
- `approval_request` messages are always routed to a human or to an approved
  playbook gate; a job can never grant one to another job.
- A `report` has a fixed schema: task id, branch, commits, files changed, tests and
  results, deviations, open concerns.

## Not decided here

- **Users / tenancy** (several people or teams on one appliance): roles, per-user
  account pools, shared vs private memory. Separate ADR when needed.
- **L2 storage backend** beyond Qdrant (e.g. a local embedded option for small
  installs).

## Consequences

- Memory, tool selection and inter-agent messages become properties of the platform,
  so they also hold for agents that do not read the project's rules.
- Adapters get more work: each provider needs name mapping for drivers and a hook
  shim for signals.
- The page-in step costs tokens on every session start; k and the query set must be
  tunable per project and measured in the usage ledger.
- Structured IPC needs a fallback path for agents without MCP; the fenced-block
  parser covers it but is less reliable.
