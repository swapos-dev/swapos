# ADR-0009: Hook protocol — one `swapos hook` entrypoint for every agent hook

- Status: accepted
- Date: 2026-11-24

## Context

Several SwapOS features run as hooks around an agent's tool calls:

- the policy gate (ARCHITECTURE §10): `PreToolUse` → `allow / deny / ask`;
- the tool-output sandbox and deterministic compaction (ARCHITECTURE §7):
  `PostToolUse` stores the full output and hands the model a summary + handle;
- later: heartbeats and signals for the supervisor (ADR-0006, ADR-0007 §3),
  the task ledger (SWAPOS-23) and the context guard (§6.4).

ADR-0007 says hooks become thin: they forward a signal to `swaposd` and apply its
answer. `swaposd` has no main loop or socket yet (SWAPOS-25), but the policy gate and
the sandbox are useful on their own today. Without one agreed protocol every feature
would ship its own hook script, settings entry and failure behaviour.

Claude Code's hook contract (checked against the current docs, 2026-11-24):

- Input on stdin, JSON: `session_id`, `transcript_path`, `cwd`, `permission_mode`,
  `hook_event_name`, `tool_name`, `tool_input`, `tool_use_id`, and for `PostToolUse`
  `tool_response` (an object, or a string for a failed call) and `duration_ms`;
  `agent_id`/`agent_type` inside a sub-agent.
- Output on stdout, JSON, under `hookSpecificOutput` with `hookEventName`:
  - `PreToolUse`: `permissionDecision` (`allow` | `deny` | `ask` | `defer`),
    `permissionDecisionReason`, optional `updatedInput`. `{}` makes no decision and
    the normal permission flow applies. Across several hooks deny > defer > ask > allow.
  - `PostToolUse`: `additionalContext`, and `updatedToolOutput` to replace the tool's
    output (built-in and MCP tools). The replacement must match the tool's output
    shape; for Bash `{stdout, stderr, interrupted, isImage}`.

## Decision

1. **One binary, one entrypoint.** Every agent hook SwapOS installs is
   `swapos hook <event>` with `<event>` in lower case (`pretooluse`, `posttooluse`,
   later `sessionstart`, `stop`, …). No shell scripts, no per-feature binaries.
2. **Shared package `internal/hook`** owns the wire types (`Input`, `PreToolUse`,
   `PostToolUse` outputs), decoding, encoding and the handler registry. Features
   register a handler per event; they never parse stdin themselves.
3. **Handlers are in-process today, `swaposd` later.** Each handler is a Go function
   with the signature `func(ctx, *Input) (*Output, error)`. When `swaposd` gets its
   socket, the entrypoint forwards the input there first and falls back to the
   in-process handlers if the daemon is not running. The handler code is the same in
   both places, so the switch needs no change in the features.
4. **Several handlers on one event are combined** in the order they registered:
   `PreToolUse` decisions merge with the Claude Code precedence
   (deny > defer > ask > allow > none); the first `updatedInput` wins and later
   handlers see it; reasons are joined. `PostToolUse` `additionalContext` strings are
   joined; the last `updatedToolOutput` wins.
5. **Failure behaviour is per event and never silent:**
   - `PreToolUse`: a handler error, a timeout or undecodable input yields `ask` with
     the error as reason. It never yields `allow` and never crashes with exit 2.
   - `PostToolUse`: a handler error leaves the tool output unchanged and adds a short
     `additionalContext` note; it never drops or rewrites output on error.
   - Exit code is always 0 and stdout is always one JSON object, so a SwapOS bug
     cannot block an agent by accident; blocking is only ever an explicit `deny`.
6. **Time budget.** The entrypoint runs handlers under a context deadline
   (default 5 s, `SWAPOS_HOOK_TIMEOUT`). Handlers must not call models or the network.
7. **Adapters own the settings file.** The Claude Code adapter (SWAPOS-45) renders the
   `hooks` section that points at `swapos hook …`; other agents get the same handlers
   through their own adapter. Hook input from other agents is normalised to `Input`.

## Consequences

- Policy (SWAPOS-46), the output sandbox (SWAPOS-41) and later the ledger and the
  supervisor heartbeat all plug into one entrypoint and one test harness.
- The fail-to-`ask` rule on `PreToolUse` means a broken policy file interrupts the
  user instead of letting a gated call through; that is the intended trade-off.
- `updatedToolOutput` lets the sandbox replace large built-in tool output after the
  fact; the tool has already run, so side effects are not affected.
- When `swaposd` takes over, an unreachable daemon must not change decisions: the
  in-process fallback evaluates the same policy files.
