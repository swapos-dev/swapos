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

## Addendum (2026-11-27, accepted): how a nudge reaches a running agent

A `claude -p` process takes no further input, and a second one on the same
session would fork its history (ADR-0004). So the nudge of §4 is **stop +
resume**:

1. The supervisor records on the job that the nudge is used, then the runtime
   kills the job's process tree with the guards of a restart (nothing during a
   shutdown, a session held by another process is left alone, the cgroup must be
   empty, the account lease follows the new run).
2. It resumes the same session with the prompt "Report your status in 3 lines,
   then continue", plus the request to check the effects of an interrupted tool
   call before repeating it.

**One nudge per restart cycle.** Once nudged, a job is not nudged again before
its next counted restart, even if it made progress in between: the next stall is
a restart. A nudge does not count as a restart. Retrying or waking a job starts
over; a limit wait, a pause or a daemon restart does not. A nudge that fails
stays used (a dead agent is restarted at once, a live one after another
`stall_after`), unless it left the job alone (shutdown, session held elsewhere).
A job whose agent only ever hangs is therefore launched at most
`1 + 2 × max_restarts + 1` times for stalls (8 with the defaults) before it
fails.

**Progress** in a transcript (§3) is narrowed to what shows the agent working:
answers of a real model and results of tools that ran. Prompts (including the
resume and nudge prompts), meta and synthetic messages, API errors and
interrupted-call placeholders do not count, because a mere launch writes them.

**Cost.** A running tool call is interrupted and its work may be lost or half
done; sub-agents and background processes of the job die with the tree; and the
resumed run reads the session again (tokens, and possibly an uncached context).
A job that is quiet for a good reason pays this once per cycle, and after a
nudge its next quiet period costs a restart.

**When quiet is not a stall. This replaces, and narrows, rule 3 of §4.** Because
a nudge now kills, a job with no progress for `stall_after` is nudged or
restarted only if none of these hold:

- It waits on a child job (rule 2).
- A tool call is pending and younger than `tool_timeout`, **whatever the CPU and
  I/O figures say**. A call that waits for the network, a timer or a remote
  build uses neither. Rule 3 asked for CPU or I/O as well; that condition is
  gone. A hung call is still caught at `tool_timeout`.
- No call is pending, but the tree is measurably busy (background work), and the
  last progress is younger than `tool_timeout`. The same applies while activity
  is not known yet: the first sample after a daemon start has nothing to be
  compared with, and unknown is not idle.

Without cgroups nothing can be measured, so only the first two apply. Times in a
transcript that lie in the future count as the moment they are read.

**No free account.** If the supervisor has stopped an agent (nudge, restart,
context handoff) and no account is free to resume it, the job waits in
`suspended(limit)` → `waiting(reset)` without a reset time and is tried again
every `probe_every`. A restart in that position is counted; the launch after the
wait is that restart's (or that nudge's) launch. The job is not failed for it.
As in any wait, `max_runtime` is checked only once it runs again.

**One change at a time.** Control operations (cancel, pause, resume, retry,
wake) run beside the timers, and a kill and launch take seconds. Each job has a
lock that every change takes, and the job is read from the store only after that.
A control operation waits for a running nudge or restart and then acts on its
result; a tick skips a job that is locked. No operation holds two job locks. So a
child's end cannot be recorded while its parent's kill is still stopping it.

**Without cgroups** only the agent's process group can be killed. It is killed
when the agent ends, for whatever reason, before the agent is reaped (so the
pid cannot have been reused) and before the account lease is released. A tool
that moved to a process group or session of its own survives.

## Addendum (2026-11-27, accepted): an agent job cannot escape supervision

Agent jobs are untrusted and write their own transcript (ADR-0014), so anything
the supervisor reads from it, a usage limit included, can be made up by the job.

### No process outside the active states

**A job that is not in an active state (`running`, `stalled`, `overrun`) has no
running process.** Every way out of an active state (limit wait, wait for an
account, `done`, `failed`, `paused`, `cancelled`) first has the runtime stop the
process tree and confirm that it is gone. Cancel and Pause do the same for a job
that is queued, waiting or paused. While that cannot be confirmed (an error, a
session held by another process, a process that cannot be killed), the job keeps
its state, a `stop.failed` event is recorded (once until the state changes), the
timers try again, and a cancel or pause returns the error. This also holds for a
job that failed to launch too often, whatever its state. Without cgroups the
guarantee is only as good as the process-group kill described above.

The table of §1 gains `suspended_limit → paused`, `waiting_reset → paused` and
`stalled → done` (a nudged agent that finishes before the next look at it).

A limit suspends the job whether its agent still runs or has exited, with any
exit status, and uses no restart. A limit entry or an unanswered tool call from
before the current run is ignored: until the resumed agent answers, the
transcript still ends with it. For an adopted agent the start of the run is not
known, and everything counts.

### Bounded limit resumes

Two counters, separate from the failed launches, both kept in the timeline
(`limit.count`) and started over only when the job is queued again (retry, wake,
resume by the user):

- **In a row.** Every limit suspension adds one; only agent output of the current
  run (the narrowed definition of §3, above) sets it back to zero. After the n-th
  the resume waits at least: nothing for the first, then 1 minute doubling to 30.
  This also holds back the early resume when an account looks free, so a limit
  that the account pool contradicts is slowed at once. At the 8th the job fails.
- **In total.** The job can forge agent output, so nothing in the transcript
  resets this one: at 100 limit suspensions the job fails.

A reset time from a transcript is at most 7 days ahead (ADR-0014 §5). A limit
always waits for a reset time, so that the account stays claimed (see below):
a missing, unreadable or past one is replaced by an assumed one: 15 minutes
from when the limit is seen (`AssumedLimitFirst`), doubling with each
suspension in a row up to 5 hours (`AssumedLimitMax`). A rate limit or 429 has
no reset time and clears in minutes, so the first wait is short; a real window
keeps coming back and is waited out, and the waits before the 8th in a row add
up to about 17.7 hours, so a real limit of a few hours does not use up the 8.
Without this the job would be relaunched every `probe_every` into the same limit
and fail within about an hour. The state reason says "assumed" and the limit
event carries `assumed` for such a time. The early resume below can still end
such a wait; the bounds above still apply.

**Early resume needs a view.** Before the reset time, the account a job was
suspended on counts as free for that job only when a usage source has a reading
of the account taken after the limit event and no limit hold stands. The static
account has no such view, and neither has a pool without a usage source: it
forgets the hold after a few minutes whether or not the limit is over, and the
job would hit a real, hours-long limit until it failed. Such a job waits for the
reset time. Another account is used as soon as it is picked. What a job was
suspended on is kept in memory; after a daemon restart a few early resumes may be
spent finding it out again, within the bounds above.

### What `max_runtime` measures

`max_runtime` bounds **active time**: the sum of the time the job has spent in
active states since it was last queued, read from the state events of the
timeline (no schema change; a job of an older store is measured from the events
it already has, and one without any from `started_at`). Time waiting for a limit
reset or an account, paused or queued does not count. Time during which the
daemon was down while the job was active does. Retry, wake and a resume by the
user start it over. It is checked before the transcript is read and before a
context handoff, so neither an unreadable transcript nor a handoff that keeps
failing can switch it off. Waiting jobs have no process, so nothing has to fail
them. `expected_duration` is unchanged: time since the job first ran.

### Smaller changes

A job can be paused while it waits. When a nudge stopped the agent and no account
was free, the launch after the wait is a nudge, with its prompt. A kill over the
job socket still runs to its end when the caller hangs up, but waits at most one
minute for the job to be free.

