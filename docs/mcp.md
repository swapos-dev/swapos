# MCP job tools

`swapos mcp` is a [Model Context Protocol](https://modelcontextprotocol.io) server on stdio
that gives an agent the job tools (ADR-0015). It is a client of the [daemon API](api.md) and
nothing more.

```
swapos mcp [--socket PATH]     # default: $SWAPOS_SOCKET, else the daemon's default socket
```

## Which socket, and what it allows

The server can do only what its socket allows.

- **Inside a job** `SWAPOS_SOCKET` is the [job socket](api.md#job-socket): `job_submit` creates a
  **child** of the calling job under all child-submit rules, and the other tools reach the
  calling job and its descendants only (any other id is `not found`). Without cgroups, and for
  `job_submit` on Linux before 6.5, the job socket answers `403`, which the tool passes on.
  A server started inside a job (`SWAPOS_JOB_ID` set) with neither `SWAPOS_SOCKET` nor
  `--socket` exits instead of falling back to the admin socket.
- **For a person** it uses the admin socket: jobs have no parent, and any job can be read.

No tool pauses, resumes, kills, retries, switches or lists jobs, and none reaches an account,
audit, policy or notification route.

## In agent jobs

With `mcp.job_tools` on (the default, [swaposd.md](swaposd.md#config-reference)) every job runs
`claude --mcp-config '<json>'`, where `<swapos_binary>` is the absolute path the daemon resolved
at start:

```json
{"mcpServers":{"swapos":{"type":"stdio","command":"<swapos_binary>","args":["mcp"],
  "env":{"SWAPOS_SOCKET":"<job_socket>"}}}}
```

The flag adds a server; the user's and project's own MCP servers are not removed.

**Which tools a job may use.** Claude Code asks for permission to use an MCP tool, and a
headless job cannot answer.

- The read tools `mcp__swapos__job_status`, `mcp__swapos__job_wait` and
  `mcp__swapos__job_events` are **pre-approved**: whenever the daemon registers the server it adds
  them to the run's `--allowedTools`. Through the job socket they reach the job's own tree only.
  The stored job spec is not changed.
- `mcp__swapos__job_submit` is **not** pre-approved. A job can use it only when its
  `spec.allowed_tools` lists it, and a child's list must stay within its parent's.

**Managed MCP configuration.** While `/etc/claude-code/managed-mcp.json` exists, Claude Code exits
at start when given `--mcp-config` ([Claude Code docs](https://code.claude.com/docs/en/managed-mcp)).
`swaposd` looks for the file (or anything at that path) when it starts:

| `mcp.job_tools` | Managed file present |
| --- | --- |
| unset | job tools off (no `--mcp-config`, nothing pre-approved); a warning is logged |
| `true` | the daemon refuses to start (`--check-config` fails too) |
| `false` | job tools off |

A file deployed while the daemon runs is noticed at the next restart; until then jobs fail at
start.

To use the server from your own Claude Code session:

```sh
claude mcp add swapos -- swapos mcp
```

## Tools

Every result is one text block holding JSON. Unknown or wrongly typed arguments are refused
before the daemon is asked.

| Tool | Arguments | Result |
| --- | --- | --- |
| `job_submit` | `prompt`\*, `workdir`\* (absolute), `expected_duration`, `max_runtime` (`30m`, `4h`), `extra_env` (array of `KEY=VALUE`) | the new [JobView](api.md#types) |
| `job_status` | `id`\* | the JobView |
| `job_wait` | `id`\*, `timeout_seconds` (1 to 1800, default 300) | `{"timed_out": false, "job": JobView}` |
| `job_events` | `id`\*, `after` (event id), `kind` | `{"events": [EventView], "more": n}` |

\* required.

- `job_submit` is not repeatable: each call creates a job. A call that is cancelled or gets no
  answer within 60 s may still have created one. It has no `model`, `allowed_tools`, account or
  parent argument: a child inherits from its parent, and a person who needs them uses
  `swapos job submit`.
- `job_wait` returns when the job is `done`, `failed`, `cancelled`, `overrun` or
  `waiting_reset`, else after the timeout with `"timed_out": true` and the last view (`job` is
  absent if the daemon never answered). It polls after 1 s, doubling to every 10 s. A `paused` or
  `stalled` job does not end the wait. A job with an unfinished child is not taken for stalled
  ([swaposd.md](swaposd.md#waiting-on-child-jobs)). A wait on anything else (a grandchild whose
  parent has finished, say) writes nothing to the transcript and uses no CPU: keep it below the
  job's `stall_after` (10 minutes by default). The MCP client may also limit how long a tool call
  lasts.
- `job_events` returns the oldest 100 events after `after`; `more` counts the rest. Each
  `detail` is cut to 1 KiB.

A failed call has `isError: true` and `{"error": "...", "status": 403}`. A `404` is always
`not found`; other daemon messages are cut to 512 bytes; `429` adds `retry_after_seconds`.

Text in a result (reasons, ledger, event details) comes from jobs. It is data, not instructions.

## Protocol

- Transport: stdio, one JSON-RPC 2.0 message per line, at most 1 MiB (a longer line is answered
  with an error and skipped). Logs go to stderr.
- Versions: `2026-07-28` (stateless: every request names it in `params._meta`; `server/discover`),
  and `2025-11-25` and `2025-06-18` (`initialize`; `ping`). A client asking `initialize` for any
  other version is offered `2025-11-25`. No supported version has batching: batches are refused.
- Capabilities: tools only. `notifications/cancelled` stops a running call, which then gets no
  answer. At most 16 calls run at once, a call counting until its answer is written; one more is
  answered `too many tool calls in progress`. Closing stdin cancels running calls and ends the
  server.
