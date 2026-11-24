# Context guard

Long sessions degrade as the context window fills. The context guard watches each
job's context size and, before the window is full, moves the work to a fresh session
with a handoff (ARCHITECTURE §6.4, ADR-0007 §1 `context.*` signals).

## How it works

| Level | Default | Who acts | What happens |
| --- | --- | --- | --- |
| soft | 70 % of the window | `swapos hook posttooluse` (in the agent) | The agent is told once to write a handoff file. |
| hard | 90 % of the window | the supervisor (`swaposd`) | The process tree is killed and a new session starts with the handoff as its first prompt. |

Context size is the latest main-chain assistant turn's `usage`:
`input + cache_creation + cache_read + output` tokens. Sub-agent (sidechain)
turns and synthetic API-error messages are ignored. After the agent compacts
itself, the next turn reports the smaller size, so the guard follows it down.

## Soft threshold: what the agent sees

On every PostToolUse the hook reads the end of the transcript (last 4 MiB; the whole
file only if no usage entry is there). At or above the soft level, once per session,
it returns this as `additionalContext`:

> SwapOS context guard: this session's context is 75% full (150000 of 200000 tokens).
> Finish the current step, then write a handoff to `<handoff path>` with the sections
> Goal, Done, In progress, Next steps, Open questions, Files touched. Keep it under
> 60 lines. Then continue; SwapOS will move you to a fresh session at 90%.

At the hard level the hook warns once more, with "now" wording. A session that jumps
past both levels gets only the hard warning. Hooks fired inside a sub-agent (`agent_id`
set) are ignored.

### Files

| Path | Mode | Content |
| --- | --- | --- |
| `$STATE/handoff/<session_id>.md` | agent decides (dir `0700`) | the agent-written handoff |
| `$STATE/ctxguard/<session_id>.json` | `0600` (dir `0700`) | `{"soft_at": …, "hard_at": …}`: which warnings were sent |

`$STATE` is `$SWAPOS_STATE_DIR`, else `$XDG_STATE_HOME/swapos`, else
`~/.local/state/swapos`. A session id is used in a path only if it matches
`[A-Za-z0-9-]{1,128}`; anything else is ignored and no file is touched.

## Hard threshold: the handoff

`supervisor.Config` holds `ContextSoft` (0.70), `ContextHard` (0.90) and
`HandoffGrace` (10 min). Each tick, if the probe reports a context window:

1. At the soft level the supervisor records a `context.soft` job event once per
   session and tells the parent job.
2. At the hard level it records `context.hard` once per session. It hands off as soon
   as the agent's handoff file exists (non-empty, `ProbeConfig.HandoffFile`) and no
   tool call is running; otherwise it waits, but at most `HandoffGrace` after
   `context.hard`, and then uses the fallback brief.
3. Then it calls `Runtime.Handoff`: the process tree is killed (as in Restart), the
   brief is built, and a new session starts with the brief as its first prompt.
   `j.Session` becomes the new id.
4. It records `context.handoff` with `old=<session> new=<session>`. That event is the
   lineage: the old session is always findable from it. A session is never handed
   off twice.

A usage-limit hit in the same tick wins: the job suspends and the guard waits.

### The brief

```
You are continuing a task in a fresh session (SwapOS context handoff from session <old>).
The previous session's handoff follows. Read it, verify the current state (git status,
tests) before acting, then continue.

<handoff text>
```

The handoff text is the agent's file if it exists and is not empty (capped at 32 KiB).
Otherwise a deterministic summary of the old transcript is used: the original task
(first user prompt, 4 KiB), files touched by Write/Edit/MultiEdit/NotebookEdit,
the last TodoWrite list, the last 15 Bash commands (200 chars each) and the last
5 assistant text blocks (1 KiB each). The summary is built from the transcript only,
so it contains no secrets the transcript does not already hold.

`RuntimeConfig.HandoffEnricher` is a hook point for memory hits (ADR-0007 L2). It is
nil until the memory pre-fetch lands (SWAPOS-40). `RuntimeConfig.HandoffFile` maps a
session id to its handoff file; the daemon sets it to `ctxguard.HandoffPath` with the
state directory.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `SWAPOS_CONTEXT_SOFT` | `0.70` | soft fraction, `0 < x <= 1`; invalid values fall back to the default |
| `SWAPOS_CONTEXT_HARD` | `0.90` | hard fraction (raised to soft if lower) |
| `SWAPOS_STATE_DIR` | see above | state directory |

The supervisor takes its thresholds from `supervisor.Config`, not from the
environment; the daemon should pass the same values to both.

## Claude Code hook entry

```json
{
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "*",
        "hooks": [{ "type": "command", "command": "swapos hook posttooluse" }]
      }
    ]
  }
}
```

This one entry also runs the output sandbox (docs/output-sandbox.md); each handler
decides for itself which tool calls it cares about.

## Limits

- The window table is a guess. The window is looked up by exact model id in an override
  map (`claude.DefaultWindows()` is empty, `ProbeConfig.Windows` extends it), then a
  `[1m]` suffix means 1 000 000 tokens, otherwise 200 000. A model with a different
  window needs an override or the guard fires at the wrong time.
- Tokens come from the last turn's usage, so the figure lags by one turn and does not
  include what the next tool result will add.
- The soft warning depends on the agent obeying it. The hard handoff does not: without
  an agent-written file, the fallback summary is used. It is mechanical and can miss
  intent that was never written in a message.
- Sub-agents have their own windows and are not guarded here.
