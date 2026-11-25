# Manual end-to-end checks

Prerequisite: [README.md](README.md) steps done, `test1` has a fresh login, swaposd runs.
In every shell below:

```sh
export SWAPOS_SOCKET="$PWD/dev/.run/run/swaposd.sock"
export PATH="$PWD/dev/.run/bin:$PATH"
S=dev/.run/state
```

The tick is 15 s in this harness, so most things show within half a minute.

## 1. Account table: usage and TOKEN

```sh
swapos account ls
swapos account ls --refresh
```

Expect one row `test1`, `subscription`, with 5H and WEEKLY as percentages (not `?`), a
RESETS time, TOKEN `expires in N min` (or `ok`), STATE `ok`. Without a login, or before the
first poll, the row reads `?` and REASON `usage unknown (no_token)`. `--refresh` polls at
once; the poller keeps a 30 s spacing, so a call within 30 s of the last poll may keep the
old reading. More than 4 refreshes per account and hour answer 429.

## 2. Usage poller updates

```sh
swapos account ls --json
sleep 200
swapos account ls --json
```

The usage is re-read about every 180 s. The numbers only change if the account was used in
between; use the same account in a Claude session elsewhere if you want to see them move
(that does not touch the token). Poll errors show in `dev/.run/swaposd.log`.

## 3. Token refresh

swaposd refreshes only an **idle** account whose access token expires within 15 minutes
(`RefreshWindow`) or has expired, at most once per 10 minutes, checked every 60 s. An access
token lives a few hours (8 observed with a subscription login on 2026-11-25), so after a
fresh login the first refresh can be most of a working day away. It cannot be forced
earlier without touching the token files, which you must not do.

1. `swapos account ls`: TOKEN shows `ok` while more than 15 minutes are left.
2. Leave the daemon running and idle. Do not submit jobs on `test1` meanwhile (a running
   job refreshes the login itself and the column shows `ok`).
3. Within a minute of crossing the window TOKEN may show `expires in N min` or
   `refreshing`, then `ok` again. This can be too brief to see; the audit log is the proof.
4. Read the audit log:

```sh
grep token-refresh "$S/audit/accounts.jsonl"
```

Expect a line with route `token-refresh` and outcome `refreshed`. Lines carry only the
outcome and times, never a token. Every outcome except "not needed" is logged, so a
failure shows here too (`error: <class>`, `relogin_required`).

## 4. `relogin_required` flow

Only a dead login produces this state (`invalid_grant`, or a refresh whose answer was lost).
Do not break your working login on purpose. Use a throwaway one:

1. `dev/down.sh`; `dev/login.sh test2`; copy the `test1` block in
   `dev/.run/etc/accounts.yaml` as `test2`; `dev/up.sh`.
2. Revoke that login on the provider side (sign that Claude account's sessions out), so its
   refresh token is dead.
3. Wait until `test2` is within 15 minutes of expiry (check 3).
4. Expect in `swapos account ls`: TOKEN `relogin required`, no new work for the account.
   The audit log has `relogin_required` with route `token-refresh`.
5. Fix it: `dev/down.sh`, `rm -r dev/.run/creds/test2`, `dev/login.sh test2`, `dev/up.sh`.
   The mark clears by itself within a minute because the stored refresh token changed
   (audit: `relogin_cleared`). To clear it at once:

```sh
swapos account relogin-done test2
```

Expect audit line `relogin_done`. Run against a healthy account the command answers and
changes nothing.

## 5. A tiny job

```sh
mkdir -p "$PWD/dev/.run/work"
swapos job submit --id hello --dir "$PWD/dev/.run/work" \
  --prompt 'Reply with the single word ok. Do not use any tools.' --max-runtime 10m
swapos job ls
swapos job show hello
swapos job logs hello -n 50
```

Expect state `queued`, then `running` within a tick or two, then `done` after the agent
exits 0. While it runs `swapos account ls` shows `RUN 1` for `test1`. `show` lists the
events (a first start has no `account.switch`). `logs` prints the transcript lines; the
files are in `dev/.run/state/logs/hello/`. `swapos audit --limit 5` lists the policy
decisions of the PreToolUse hook (empty is fine when the agent used no tool).

If the job stays `queued`, read `dev/.run/swaposd.log` for the "no account available"
warning and the REASON column of `swapos account ls`.

## 6. A job on an account at its 5-hour limit

Do not burn quota to hit a real limit. The pool is enabled in the example accounts file,
so the 5h threshold (90 by default) applies even with one account.

- **Real reading.** If `swapos account ls` shows 5H at or above 90, submit a job as in
  check 5: it must not start. It stays `queued` (or `waiting_reset` after a limit hit) and
  REASON reads `5h window at N%`; at 98 or more `hard threshold`; after a limit event
  recorded from a transcript `limit hit`. The daemon logs "no account available" with the
  time it expects an account, at most once every 10 minutes.
- **Lower the threshold.** Stop the daemon, add `threshold: { 5h: 1 }` under `policy:` in
  `dev/.run/etc/accounts.yaml`, `dev/up.sh`, wait for a usage reading. Any 5h usage above
  1 % now puts `test1` over the threshold: submit a job and expect it to wait with REASON
  `5h window at N%`. Remove the line and restart afterwards.
- **Drain** (same refusal path, no quota needed): `swapos account drain test1`, submit,
  expect the job to wait with REASON `drained`; `swapos account undrain test1` and the next
  tick starts it.

`swapos account unlimit test1` drops a limit hold recorded from a job's transcript.

## 7. Restart keeps state

```sh
swapos account drain test1
swapos job ls
dev/down.sh
dev/up.sh
swapos job ls
swapos account ls
```

Expect the same jobs and `test1` still drained (`accounts-state.json` in the state dir).
Not kept across a restart: limit holds, last use and hysteresis memory (rebuilt from usage
readings). A job that was `running` is restarted from its session by reconcile; without
cgroups its old agent process may keep running (see README). Finish with
`swapos account undrain test1`.

## 8. Clean up

```sh
dev/down.sh              # keeps state and logins
dev/down.sh --purge      # deletes dev/.run, including the stored test logins
```

`--purge` removes the test logins from this box only. To end such a login for good, sign
that Claude account's sessions out on the provider side.
