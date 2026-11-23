# ADR-0006: SwapOS owns scheduling — every task is a supervised job

- Status: accepted
- Date: 2026-11-23

## Context

An agent does not reliably notice what happens to the work it started. In practice:

- A delegated task hit a usage limit mid-run and was never resumed, because the
  automatic switch did not apply (no eligible account yet, a wrapper script exited,
  the parent session ended).
- Tasks ran for several hours while the parent agent assumed they were still
  "in progress": nobody compared wall-clock time with what the task should take,
  and nobody looked at whether it was still making progress.

Leaving this to prompts ("check your delegates") does not work: the parent may be
idle, out of quota or compacted. Like an OS kernel or init system, SwapOS must
own the timers, not the agents.

## Decision

`swaposd` runs a **job scheduler and supervisor**. Every unit of agent work — a
top-level task, a delegate, a sub-agent, a scheduled routine — is a **job** with
its own timers. Agents submit and query jobs; they never keep their own clocks.

### 1. Job model

- Fields: id, parent id (job tree: commander → delegates → sub-agents), project,
  worktree, session id, account, priority, created/started/finished times,
  `expected_duration`, `max_runtime`, `stall_after`, token budget, retry count,
  last progress time, state, reason.
- States:

  ```
  queued → running ⇄ suspended(limit) → waiting(reset) → running
                ↘ stalled → (resumed | restarted | failed)
                ↘ overrun → (continued | stopped)
  running → done | failed | cancelled
  ```
- Stored in SQLite (WAL), so jobs and timers survive a `swaposd` restart or a
  reboot. On start, `swaposd` reconciles: every job marked `running` whose process
  is gone becomes `suspended` and is resumed by the normal rules (ADR-0004 ledger).

### 2. Process ownership

Each job runs in its own cgroup (v2) under `swaposd`: one process tree, CPU and
memory limits per job, a clean kill of the whole tree, and per-job resource
accounting. No job is started by a shell script that can exit and lose it.

### 3. Progress detection (heartbeat)

Every 30 s the supervisor reads, per running job:

| Signal | Source |
| --- | --- |
| Transcript appended / stream events | session store (ADR-0004), stream-json |
| Tool calls started/finished | `PreToolUse` / `PostToolUse` hooks → `swaposd` |
| Commits, file changes in the worktree | git / inotify |
| CPU and I/O of the process tree | cgroup stats |
| Limit messages / HTTP 429 | stream |

"Progress" = new transcript entries, tool events, commits or file changes.
CPU alone is not progress, but it tells a long build apart from a hung process.

### 4. Timers and what they do

| Timer | Default | Action |
| --- | --- | --- |
| `stall_after` (no progress) | 10 min | Classify the stall (below) |
| `expected_duration` (given by the submitter, or estimated from similar past jobs) | per task | At 1.5×: notify the parent; at 2×: mark `overrun`, ask the parent to continue or stop |
| `max_runtime` | 4 h | Checkpoint, stop the job, notify the parent and the user |
| Limit reset wake-up | reset time + 2 min | Resume `waiting(reset)` jobs (ADR-0005 picks the account) |
| Probe while waiting | every 5 min | Resume early if any account becomes eligible (switch or early reset) |
| Parent watchdog | 15 min | If a parent job is idle/gone while children finished or failed, wake it with a summary (or notify the user) |
| Scheduled routines | cron spec | Start a new job |

Stall classification:
1. A limit message is pending → `suspended(limit)` → `waiting(reset)`.
2. Waiting on a child job → not a stall; the clock moves to the child.
3. A tool is running and the process tree uses CPU or I/O (build, test, install) →
   not a stall until `tool_timeout` (default 30 min).
4. Otherwise → `stalled`: send one nudge (resume with "report status and
   continue"); if there is still no progress after another `stall_after`, kill the
   tree, resume from the ledger on a fresh process; after 3 restarts → `failed`,
   escalate.

### 5. Notifications go to the parent, not only to logs

The supervisor pushes events (`done`, `failed`, `stalled`, `overrun`,
`suspended(limit)`, `resumed`) to the parent job: if the parent session is running,
as a message it receives on its next turn (hook / MCP); if it is idle, by
resuming it with the event; if it is a human, through the UI, CLI and an optional
push channel. A parent can no longer "not notice" that a child finished hours ago.

### 6. Queueing and capacity

- One queue with priorities and fairness per project.
- Admission control: per-account concurrency (ADR-0005), a global job cap, and
  host capacity from the resource monitor (do not start a job if free memory or
  disk is below a floor).
- Dependencies between jobs (`after: <job>`), so a plan can be submitted at once and
  run in order.

### 7. Interfaces

- `swapos job submit|ls|show|logs|tree|pause|resume|kill|retry`
- `swapos job ls` shows for each job: state, runtime vs expected, last progress,
  account, tokens used, next timer.
- MCP tools for agents: `job_submit`, `job_status`, `job_wait`, `job_events`, so
  a commander delegates and waits through SwapOS instead of its own sleep loops.
- TUI/web: live job tree with timers and an event timeline.

## Consequences

- The supervisor is the most critical part of `swaposd`; it needs tests with a fake
  clock and fake agent processes (stall, limit, crash, reboot scenarios).
- Default timers are guesses; they are configurable per project and per job, and
  the usage ledger will let us tune `expected_duration` from history.
- Agents need a little discipline: give an `expected_duration` when submitting;
  SwapOS falls back to estimates when they do not.
- Replaces ad-hoc wrapper scripts ("sleep until reset, then resume") completely.
