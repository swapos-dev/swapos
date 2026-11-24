# Daemon API

`swaposd` exposes a small control API for jobs (ADR-0006). It is HTTP with JSON
bodies, served over a **unix socket**, using only the Go standard library. The
`swapos job …` commands are a client of it; scripts can use `curl --unix-socket`.

## Socket and access

| Who runs the daemon | Default socket |
| --- | --- |
| root | `/run/swapos/swaposd.sock` |
| other user | `$XDG_RUNTIME_DIR/swapos/swaposd.sock`, else `~/.local/state/swapos/swaposd.sock` |

Clients (`swapos job`) pick the socket in this order: `--socket PATH`, the
`SWAPOS_SOCKET` environment variable, the default above.

- The socket is created with mode `0600`; its directory with `0700` if missing. An existing
  directory must be a real directory owned by the daemon's uid and not writable by group or
  others, otherwise the daemon refuses to listen.
- Every connection is checked with `SO_PEERCRED`. It is accepted only if the peer
  process runs as the daemon's own uid or as root (uid 0). Anything else is closed
  at once and logged. On a platform without `SO_PEERCRED` every connection is
  refused.
- On start the daemon removes a leftover socket only if the path is a socket and
  nothing accepts on it. A live socket, a regular file, a symlink or a directory
  at that path is an error and is left untouched.
- There is no authentication beyond this. Do not forward the socket to other hosts.

## Conventions

- Job ids match `[A-Za-z0-9][A-Za-z0-9._-]{0,63}` (so `.`, `..` and hidden names are refused).
- Request bodies are capped at 1 MiB (`413` above that) and must not contain
  unknown fields (`400`).
- Durations are Go duration strings: `30m`, `4h`.
- Every error has the body `{"error": "message"}`:

| Status | Meaning |
| --- | --- |
| 400 | bad input: invalid id, JSON, duration, state or `lines` |
| 404 | unknown job, or unknown route |
| 405 | wrong method for the route |
| 409 | the job's state does not allow it, or the id already exists |
| 413 | request body over 1 MiB |
| 500 | anything else |
| 501 | the daemon has no log source, or no audit log |

## Routes

| Method and path | Purpose |
| --- | --- |
| `GET /v1/health` | `{"version": "…"}` |
| `POST /v1/jobs` | submit; `201` with a `JobView` |
| `GET /v1/jobs?state=S…` | list, `state` repeatable; array of `JobView` |
| `GET /v1/jobs/{id}` | one `JobView` |
| `GET /v1/jobs/{id}/events` | timeline, array of `EventView` |
| `GET /v1/jobs/{id}/tree` | the job and its descendants, a `TreeNode` |
| `GET /v1/jobs/{id}/logs?lines=N` | last N transcript lines as `text/plain`; default 200, max 5000 |
| `POST /v1/jobs/{id}/pause` | stop the process, keep the session; state `paused` |
| `POST /v1/jobs/{id}/resume` | `paused` → `queued`; the next tick starts it and resumes the session |
| `POST /v1/jobs/{id}/kill` | cancel the job |
| `POST /v1/jobs/{id}/retry` | `failed` or `cancelled` → `queued`; keeps the session, resets restarts, nudges and the runtime clock |

| `POST /v1/audit` | append one policy audit record (an `AuditRecord`); `204` |
| `GET /v1/audit?session=&decision=&since=&limit=` | audit records, oldest first: `{"records": […], "skipped": n}` |

The audit routes are used by the policy hook and `swapos audit` (`docs/policies.md`, "Audit").
`POST` takes the record as the body: `time` (RFC 3339), `session_id`, `agent_id` (optional),
`tool_use_id`, `tool`, `cwd`, `decision` (`allow`, `ask`, `deny` or `error`), `rules`
(`[{id, decision, source}]`, at most 64), `reason`, `input_sha256`, `summary`. The record is
validated (`400`): a known decision, a time, and field lengths (ids 256 bytes, `cwd` and `reason`
4096, `summary` 512 plus the `…`). The body cap and strict decoding of the other routes apply.
`GET` filters by exact `session`, by `decision`, and by age (`since` is a duration such as `1h`);
`limit` keeps the newest N records (default 100, max 1000). `skipped` counts unreadable lines in
the log files. Without an audit log both routes answer `501`.

`pause`, `resume`, `kill` and `retry` take an optional body `{"reason": "…"}` and
answer with the job's new `JobView`. Pausing is allowed from `queued`, `running`,
`stalled` and `overrun`. A paused job is ignored by the supervisor until resumed
or killed; the time on hold does not count toward its runtime limits.

States: `queued`, `running`, `suspended_limit`, `waiting_reset`, `stalled`,
`overrun`, `paused`, `done`, `failed`, `cancelled`.

## Types

`SubmitRequest`:

```json
{
  "id": "optional-id",
  "parent_id": "", "project": "", "session": "", "account": "",
  "expected_duration": "30m", "max_runtime": "4h", "stall_after": "10m",
  "spec": {
    "dir": "/absolute/path", "prompt": "first prompt",
    "model": "", "effort": "", "allowed_tools": ["Read"], "extra_env": ["KEY=VALUE"],
    "cpu": 0, "memory_max": 0, "swap_max": 0, "no_swap": false, "pids_max": 0
  }
}
```

`spec.dir` must be absolute. `spec.prompt` is required unless `session` is set
(resuming an existing session). An empty `id` is generated (`job-` + 12 hex
digits). The spec is stored with the job, so the job can be resumed or retried
after a daemon restart. Resource limits are the cgroup limits (bytes, cores); 0
means none.

`JobView`: `id`, `parent_id`, `project`, `session`, `account`, `state`, `reason`,
`created_at`, `started_at`, `finished_at`, `last_progress` (RFC 3339; the last
three are left out when unset), `restarts`, `nudges`.

`EventView`: `id`, `job_id`, `at`, `kind`, `detail`.

`TreeNode`: `{"job": JobView, "children": [TreeNode…]}`.

## Examples

```sh
S=/run/swapos/swaposd.sock   # or $XDG_RUNTIME_DIR/swapos/swaposd.sock

curl --unix-socket $S http://swaposd/v1/health

curl --unix-socket $S -X POST http://swaposd/v1/jobs \
  -d '{"id":"demo","spec":{"dir":"/srv/project","prompt":"Run the tests and fix failures"}}'

curl --unix-socket $S 'http://swaposd/v1/jobs?state=running&state=paused'
curl --unix-socket $S http://swaposd/v1/jobs/demo/events
curl --unix-socket $S 'http://swaposd/v1/jobs/demo/logs?lines=50'

curl --unix-socket $S -X POST http://swaposd/v1/jobs/demo/pause -d '{"reason":"lunch"}'
curl --unix-socket $S -X POST http://swaposd/v1/jobs/demo/resume
curl --unix-socket $S -X POST http://swaposd/v1/jobs/demo/kill
curl --unix-socket $S -X POST http://swaposd/v1/jobs/demo/retry
```

The host name in the URL is ignored; any name works.

## CLI

```sh
swapos job submit --dir /srv/project --prompt "…" [--id demo] [--model M] [--parent ID] \
                  [--expected 30m] [--max-runtime 4h] [--allowed-tools Read,Grep]
swapos job submit --dir /srv/project --prompt-file task.md
swapos job ls [--state running] [--json]
swapos job show demo [--json]        # job and its last 20 events
swapos job logs demo -n 200
swapos job tree demo
swapos job pause|resume|kill|retry demo [--reason "…"]
swapos audit [--session ID] [--decision deny] [--since 1h] [--limit 100] [--json]
```

`swapos audit` prints a table (time, decision, tool, rule ids, summary cut to 80 characters).
If the daemon cannot be reached it reads the audit files in the state directory and says so
on stderr.

`submit` prints the job id. On failure the command prints the daemon's error
message and exits 1; usage errors exit 2.
