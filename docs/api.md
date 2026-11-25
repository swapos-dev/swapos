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
  at once and logged. ADR-0014 adds a job socket for agent jobs with its own
  peer rule and a small route set; that change is not implemented yet. On a platform without `SO_PEERCRED` every connection is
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
| 429 | a usage refresh was asked too soon or the poller is blocked; `Retry-After` header and `retry_after` (seconds) in the body |
| 500 | anything else |
| 501 | the daemon has no log source, no audit log, no account pool (static account mode) or no usage source |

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
| `POST /v1/jobs/{id}/switch` | account pool: ask that the job's next start or resume uses an account (or strategy); a `SwitchResponse` |
| `GET /v1/accounts` | account pool: the account table, an array of `AccountView` |
| `POST /v1/accounts/{name}/drain` | stop the account taking new work; answers its `AccountView` |
| `POST /v1/accounts/{name}/undrain` | reverse `drain` |
| `POST /v1/accounts/{name}/unlimit` | drop the limit hold of the account (a limit event from a transcript that is not real) |
| `POST /v1/accounts/{name}/relogin-done` | clear the account's `relogin_required` mark after a new sign-in (it also clears by itself when the credentials change) |
| `POST /v1/accounts/{name}/refresh` | poll the account's usage now; `429` with `retry_after` when blocked, too soon, or over 4 per account and hour |
| `POST /v1/accounts/{name}/expires` | body `{"expires_at": "2026-12-18"}`; override `expires_at` |
| `GET /v1/policy/test?project=&model=&long=` | what the account policy would pick now; a `PolicyTestResponse` |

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

### Accounts

The account routes need the account pool (`docs/accounts.md`, "The pool in swaposd"); in static
account mode every one of them, including `/v1/jobs/{id}/switch` and `/v1/policy/test`, answers
`501` with a message naming `accounts_file`. Account names match `[a-z0-9][a-z0-9_-]{0,31}`
(`400` otherwise); an unknown account is `404`. They use the same socket, peer check and body
rules as the job routes; the mutating ones (`drain`, `undrain`, `unlimit`, `relogin-done`, `refresh`, `expires`,
`switch`) are as open to the socket's peers as `kill`. Nothing in these answers is a token, a path
to or content of a credentials file, or part of the account profile. An error the daemon did not
expect is answered `500 {"error": "internal error"}`; the detail is only in the daemon log. A
failing usage source is `502` with its error class (`unauthorized`, `timeout`, …) and nothing else.

**Audit.** Every call of the mutating account routes is appended to
`<state_dir>/audit/accounts.jsonl` (`0600`, directory `0700`, `O_NOFOLLOW`), also when it was
refused: `time`, `route` (the pattern, e.g. `POST /v1/accounts/{name}/drain`), `account` or `job`,
`peer_uid` and `peer_pid` (SO_PEERCRED; `-1` if unknown), `result` (`ok`/`error`), `status` and
`detail` (the request's own parameters, e.g. the requested account and strategy of a `switch`). A
failed write is logged and does not undo the call.

**Known limit.** The socket is open to every process of the daemon's own uid (and root), and the
jobs run as that uid. A job can therefore call these routes (drain an account, unlimit, switch
jobs) today. The audit log shows the pid but does not stop it. Follow-up: keep the socket out of
the job sandboxes (a separate user or mount namespace for jobs).

`AccountView`: `name`, `kind`, `priority` (left out when unset), `tags`, `usage` (a map from
window name, `5h`, `weekly` or `weekly:<model family>`, to `{"used_pct", "resets_at"}`; empty
when the usage is unknown or stale), `usage_source`, `fetched_at`, `stale`, `poll`
(`last_error` class, `last_success`, `next_poll`, `blocked_until`), `expires_at`, `running`
(sessions on the account), `drained`, `limited_until`, `unavailable` (its credentials could not
be prepared recently), `eligible` (it could take a new job now, for an empty request) and
`reason` (why not).

`POST /v1/accounts/{name}/expires` takes `{"expires_at": "…"}`: a date (start of that day in
`policy.timezone`), an RFC 3339 time, or `""`/`"none"` to remove the override (`400` for
anything else).

`POST /v1/accounts/{name}/refresh` polls the account's usage now. The poller keeps its spacing
(30 s after any attempt) and any backoff or `429` block of the source: then the answer is `429`
with the number of seconds to wait in `retry_after` and the `Retry-After` header. `409` when a
poll for the account is already running; `501` when no usage source is enabled.

`POST /v1/jobs/{id}/switch` takes `{"account": "second", "strategy": "best"}`. `account` empty
means "let the policy choose", `strategy` (a comma separated chain, e.g.
`reset-soonest:weekly,best`) replaces the configured chain for that one pick, both empty clears an
earlier request. Unknown job `404`, finished job `409`, bad strategy `400`. It does **not**
interrupt a running process: it applies when the job is next started or resumed. The answer is
`{"job": JobView, "account", "strategy", "applies": "…"}`.

`GET /v1/policy/test` evaluates the policy for a new job: `project` (absolute path, optional),
`model`, `long` (`true`/`false`). `PolicyTestResponse`: `project`, `model`, `long`, `picked`,
`wait` and `until` (the policy would wait; `until` when known), `reason`, `chain` (strategies
consulted), `accounts` (per account: `eligible`, `picked`, `reasons`, `trigger`,
`trigger_reason`, `trigger_hard`, `scores`).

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

# account pool
curl --unix-socket $S http://swaposd/v1/accounts
curl --unix-socket $S -X POST http://swaposd/v1/accounts/main/drain
curl --unix-socket $S -X POST http://swaposd/v1/accounts/main/expires -d '{"expires_at":"2026-12-18"}'
curl --unix-socket $S -X POST http://swaposd/v1/jobs/demo/switch -d '{"account":"second"}'
curl --unix-socket $S 'http://swaposd/v1/policy/test?model=claude-opus-5-5&long=true'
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
swapos account ls [--json] [--refresh]
swapos account drain|undrain|unlimit main
swapos account set main --expires 2026-12-18      # or RFC 3339, or none
swapos switch demo [second] [--strategy reset-soonest:weekly,best]
swapos policy test [--project DIR] [--model M] [--long] [--json]
```

`swapos account ls` prints `NAME KIND 5H WEEKLY MODEL-WEEKLY RESETS EXPIRES RUN STATE REASON`.
`?` is an unknown usage reading, `RESETS` the time left of the 5h and weekly windows, `RUN` the
running sessions, `STATE` one of `ok`, `drained`, `limited`, `no-creds`, `expired`, `wait` (not
eligible for another reason, see `REASON`). `--refresh` asks every account's poller first and
prints which ones are blocked and for how long on stderr. `swapos switch` applies at the job's
next start or resume (see above); without an account or a strategy it clears the request.

`swapos policy test` without `--tool` is the account policy dry run: it asks the daemon, and if
the daemon is not running it evaluates `accounts.yaml` itself (`--accounts FILE`,
`$SWAPOS_ACCOUNTS_FILE`, else `/etc/swapos/accounts.yaml`) with usage, running sessions and
limits unknown, and says so. With `--tool`, `--input` or `--cwd` it is the tool-call policy gate
test of `docs/policies.md`, as before.

`swapos audit` prints a table (time, decision, tool, rule ids, summary cut to 80 characters).
If the daemon cannot be reached it reads the audit files in the state directory and says so
on stderr.

`submit` prints the job id. On failure the command prints the daemon's error
message and exits 1; usage errors exit 2.
