# ADR-0015: MCP job tools over stdio

- Status: accepted (2026-11-27)
- Date: 2026-11-27
- Amends: docs/ARCHITECTURE.md §3 (the "Wire" row: MCP for agents)

## Context

Agents supervised by `swaposd` should submit and follow jobs as tools, not by composing
`swapos job …` shell commands. The architecture names MCP over streamable HTTP for agents.

On the job socket the daemon identifies a caller by the cgroup of the peer process
(ADR-0014 §6). An HTTP endpoint for MCP would need a network listener (or a second unix socket
that the MCP client cannot dial), its own authentication, and a way to tie a request to a job: a
token a job can read from another process of the same uid.

## Decision

### 1. A stdio server, one per agent session

`swapos mcp` is an MCP server on stdin and stdout. Claude Code starts it as a child process of
the agent, so it is in the job's cgroup and **is** the job to the daemon. It opens no listener and
holds no credential. It is written with the standard library only.

### 2. A client of the daemon API

It uses the same API client as the `swapos` commands, on `SWAPOS_SOCKET`. Authorisation stays in
the daemon: inside a job every submit is a child of the caller and every ADR-0014 limit applies;
a person gets what the admin socket gives. Inside a job it never falls back to the default socket.
The tools are `job_submit`, `job_status`, `job_wait` and `job_events` (`docs/mcp.md`); job ids
are checked before they enter a request path.

### 3. Wiring

`swaposd` passes `--mcp-config` with inline JSON to every agent run, naming the job socket and
the absolute path of `swapos_binary` (a relative value is resolved by the daemon at start, for the
hook commands too, and never inside the job). The config key `mcp.job_tools` (default `true`)
switches it off. Which hooks run and how they are delivered (ADR-0009, ADR-0010) is unchanged.

A deployed `/etc/claude-code/managed-mcp.json` makes Claude Code refuse `--mcp-config`. With the
key unset the daemon then leaves the tools off and logs a warning; with an explicit `true` it
refuses to start.

`job_status`, `job_wait` and `job_events` are pre-approved (`--allowedTools`) in every job that
gets the server: they read the job's own tree. `job_submit` is not: it starts agents, so a job
may use it only if its `allowed_tools` lists it, and a child's list stays within its parent's.

A job with a direct child that is not in a final state is not stalled, however quiet
(ADR-0006, "waiting on a child"), and keeps one `stall_after` after a child finished.
`max_runtime` still applies.

### 4. Protocol versions

The stateless revision `2026-07-28` and the `initialize` revisions `2025-11-25` and
`2025-06-18`. Revisions with JSON-RPC batching are not supported.

### 5. Streamable HTTP later

Streamable HTTP stays the plan for remote clients (Web UI, claude.ai), with its own
authentication, in a later ADR.

## Consequences

- One small extra process per agent session, counted in the job's cgroup limits.
- `swapos_binary` is now also run as an MCP server; with `job_user` the existing rule that the job
  user cannot write it covers this.
- A hung parent with an unfinished child is ended only by `max_runtime`.
- `job_wait` is a quiet tool call: a job without an unfinished child that waits longer than its
  `stall_after` can still be taken for stalled. The default wait (300 s) is below the default
  `stall_after` (10 min).
- `--mcp-config` adds to the MCP servers the user or project configured; SwapOS does not remove
  or restrict those. The server name `swapos` is not reserved against them.
- The protocol is maintained by hand and must follow new MCP revisions.

## Alternatives

- **Streamable HTTP in `swaposd`:** needs a listener and a per-job secret, and loses the cgroup
  identity. Deferred to remote clients.
- **An MCP SDK:** a new dependency for four tools and a handful of methods.
- **Only the CLI through the Bash tool:** needs shell permission to submit a job, and gives the
  agent no input schema.
