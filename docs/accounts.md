# accounts.yaml and the account switching policy

`/etc/swapos/accounts.yaml` tells `swaposd` which accounts exist and when work
moves between them. On the Alpine image `/etc` is rebuilt at every boot, so the
file comes from user-data or, if there is none, from the saved copy at
`/var/lib/swapos/config/accounts.yaml` on the data volume, which `swapos init apply`
installs before `swaposd` starts ([first boot](first-boot.md#4-agent-account-login-optional)). The rules are in
[ADR-0005](adr/0005-account-switching-policy.md); this page is the file format.
The file holds no credentials: those live in the credential store. A key named
like `token`, `secret`, `password` or `credential` anywhere in the file is
refused, and so is any key the loader does not know.

The engine is `internal/account`: pure functions over an account table. It reads
no clock and calls no provider; the daemon passes in usage, running sessions and
the time.

## Pooling is off by default

```yaml
pool:
  enabled: false   # default
```

While the pool is disabled only one account is ever used: `policy.default`, or
else the lowest `priority`, then the name. Usage percentages never move work off
it. When it is limited, out of budget, drained, expired or at its concurrency cap,
the decision is to wait (until its reset when that is known). Switch it on only
if your provider terms allow using several accounts.

## Policy

```yaml
policy:
  default: main                    # pool disabled: the one account (optional)
  strategy: [expiring-first, reset-soonest:weekly, best]
  threshold:      { 5h: 90, weekly: 95 }
  hard_threshold: { 5h: 98, weekly: 99 }
  expiry_warning: 24h
  concurrency: 3
  allow_paid: false
  cooldown: 2m
  hysteresis: 5                    # points
  tolerance: { pct: 2, time: 5m }
  best_weights: { 5h: 0.5, weekly: 0.5 }
  usage_stale_after: 15m
  timezone: UTC                    # IANA name, used by schedules and date-only expires_at
```

Every value shown is the default.

- **threshold**: at this `used_pct` an account stops taking new work. Windows are
  `5h`, `weekly` and per-model `weekly:opus|sonnet|haiku|fable`. A per-model
  window without its own value uses the `weekly` value.
- **hard_threshold**: at this level (and on a limit hit) running sessions move too.
  It is never lower than the soft threshold of the same account.
- **expiry_warning**: within this time of `expires_at` the account gets no long tasks.
- **cooldown**: a session that switched less than this ago keeps its account while
  that is still eligible, except after a limit hit or hard threshold.
- **hysteresis**: an account left on a window is eligible again only below
  `threshold - hysteresis` on that window, or after the window reset.
- **tolerance**: two accounts count as equal for a strategy when they differ by no
  more than `pct` points (`best`) or `time` (`reset-soonest`, `expiring-first`).
  The next strategy in the chain then decides.
- **usage_stale_after**: older usage counts as unknown.

## Strategies

`strategy` is a chain. The first strategy ranks the eligible accounts; those within
the tolerance of the best go on to the next one. What is left after the chain is
ordered by `priority`, then name.

| Strategy | Picks the account that |
| --- | --- |
| `best` | has the most headroom, weighted by `best_weights` |
| `reset-soonest[:5h\|weekly\|any]` | has the earliest reset of that window (bare = `any`) |
| `expiring-first` | has the earliest `expires_at`; accounts without one rank last |
| `fill-first` | is first by `priority`; the current account is kept while eligible |
| `next-available` | is first by `priority` among the eligible ones |
| `round-robin` | was used least recently |
| `cost-aware` | costs least: subscriptions, then API keys by share of budget spent |

An account whose usage is unknown (never fetched, stale, window not reported)
passes the usage filters but ranks after every account with known usage in `best`
and `reset-soonest`. The decision reason then says `usage unknown`.

## Accounts

```yaml
accounts:
  - name: main                     # ^[a-z0-9][a-z0-9_-]{0,31}$, unique
    kind: subscription             # subscription | api_key
    priority: 1                    # lower first; without one the account comes last
    tags: [work]
    threshold:      { 5h: 99 }     # overrides, per window
    hard_threshold: { 5h: 99 }
    reserve: 10%                   # kept free for interactive use (10 also works)
    expires_at: 2026-12-18         # date (start of that day in policy.timezone) or RFC3339
    concurrency: 3                 # running sessions; default policy.concurrency
    budget: { day_usd: 5, month_usd: 50 }
    refresh: true                  # refresh this login's token while idle (default; see "Token refresh")
    schedule:
      - { days: [mon, tue, wed, thu, fri], from: "09:00", to: "18:00", mode: reserve }
```

- **reserve**: for non-interactive requests the threshold is lowered by this many
  points.
- **budget**: an account with a budget is skipped once the day or month spend
  reaches it. An `api_key` account must have one, and is only ever used when
  `policy.allow_paid` is true.
- **schedule**: `mode: reserve` leaves the account to interactive requests in that
  window, `mode: exclude` to nobody. Omitted `days` means every day. A window with
  `to` at or before `from` crosses midnight and belongs to the day it starts on.
  `to: "24:00"` is allowed.

## Projects

```yaml
projects:
  - match: "/work/firmware/*"
    pin: [main]          # only these accounts
  - match: "/work/secret/*"
    exclude: [api]
```

`match` is a glob (`path.Match` rules) on the absolute project directory. A
trailing `/*` matches the directory and everything below it. A pattern that does
not start with `/`, like `firmware/*`, matches the trailing path segments of the
directory. The first matching entry wins.

## What makes an account ineligible

In this order: project pin or exclude, `api_key` without `allow_paid`, budget,
limit hit, expiry, hard and soft thresholds (5h, weekly and the weekly window of
the requested model), manual drain, schedule, the concurrency cap, hysteresis. Every
rejected account gets a reason in the decision. If none is eligible the decision is
to wait until the earliest window reset or end of limit among the accounts that
would then be free, never to fall through to a paid key.

## Credentials

Package `internal/account/creds` gives every account its own `CLAUDE_CONFIG_DIR`
(ADR-0004) and keeps the login on disk safe. OpenBao (ADR-0002, SWAPOS-35) will
implement the same `Source` interface later.

**Source.** `Source` has `Load(ctx, account)` and `Store(ctx, account, files)`.
Only two file names are ever handled:

- `.credentials.json`, the Claude Code login: a JSON object with a non-empty
  string `claudeAiOauth.accessToken`, at most 64 KiB.
- `.claude.json`, the account profile: a JSON object, at most 16 MiB.

Anything else is an error and is never stored. Error messages never contain file content.

**FileSource** (default `/var/lib/swapos/accounts`) keeps `<Dir>/<account>/`.
Account names match `^[a-z0-9][a-z0-9_-]{0,31}$`. The base directory and the
account directory must be real directories owned by the daemon's euid with mode
0700. Files must be regular, owned by the euid, mode 0600. A violation is an
error, never a silent fix. Every file operation inside the account directory goes
through an `os.Root`, so a symlink in any component cannot lead out of it.
`Store` is atomic: temp file (0600) in the same directory, fsync, rename, fsync of
the directory. It keeps the previous good copy of a changed file as
`<file>.prev` (0600) so a bad write can be rolled back by hand; `.prev` files are
never loaded or synced. Leftover `.tmp-*` files older than a minute are swept on
`Load` and `Prepare`.

**Materializer** (default run dir `/run/swapos/accounts`, a tmpfs):

- **Run copy layout (ADR-0014).** `<RunDir>/<account>/` is the directory that is
  job-owned while a job runs; `<RunDir>/<account>/config/` is the
  `CLAUDE_CONFIG_DIR` (`ConfigDir(account)`; `AccountDir(account)` is the parent).
  Claude Code makes its sibling lock dir `<account>/config.lock` in the parent, which
  is why the job must own it. Older run copies (files directly in `<account>/`) are
  not migrated: the run dir is a tmpfs, so they are gone after a reboot, and a stale
  one is re-materialized by the next `Acquire`/`Prepare` (remove it with `Discard`
  if the owner rule below rejects it). The run dir itself is root's and 0700, or
  0711 once a job uid is in use, so the job can reach its own `<account>/`.
- `Prepare` creates `<RunDir>/<account>/config` (0700) and writes the files (0600). With
  `RequireTmpfs` it checks the nearest existing ancestor before creating a new
  run dir, checks the run dir afterwards, and removes a run dir it just created
  if that check fails. Non-Linux systems report "unsupported".
- The two files are handled independently. A bad `.claude.json` never blocks
  `.credentials.json`, and the other way round. Errors of both are joined.
- **Which side wins.** If both sides have credentials and they differ, the one
  with the later `claudeAiOauth.expiresAt` wins; the run dir wins on a tie or when
  either side lacks `expiresAt`. So an operator re-login in the source is picked
  up by the next `Prepare` (the source profile comes with it), and a stale run dir
  never overwrites a newer source in `Sync`. Otherwise a changed run-dir file is
  stored back to the source (the profile follows the same "run dir wins" rule).
- **Invalid files.** A run-dir `.credentials.json` that is not valid is never
  stored and never replaced by the older source copy (Claude Code may be
  mid-write). A broken run-dir profile is restored from the source by `Prepare`.
- **Identity pin.** If the source `.claude.json` has `oauthAccount.accountUuid`, a
  sync whose run-dir `.claude.json` has a different or missing `accountUuid` is
  rejected for both files (`ErrIdentity`). A job cannot swap another account's
  login into this one.
- `Sync` copies changed run-dir files to the source (a refresh survives a reboot).
  A symlink, a file that is not 0600 or not owned by the euid is an error and is
  not read.
- `Remove` runs `Sync`, then deletes `<RunDir>/<account>` (no symlink followed).
  The dir is kept and an error returned while the run-dir credentials differ from
  the source and could not be stored (invalid, identity mismatch, store failure)
  **and whenever a file is `ErrInsecure`**: a file the job made insecure (chmod,
  symlink, foreign owner, not a regular file) might hold a refreshed token, so it is
  never "safe to delete" (before ADR-0014 an unreadable or equal credentials file
  was an exception; that is gone). `Discard` deletes the run dir without syncing;
  it is the explicit way out after `ErrIdentity`, `ErrInsecure` that an operator
  has looked at, or a broken token. Both refuse with `ErrInUse` while a job holds
  the copy.
- **Job-owned run copy (`Acquire`, ADR-0014 §2).**
  `Acquire(ctx, account, jobUID) (configDir, release func() error, err)`:
  - The first `Acquire` materializes the copy like `Prepare`, then, when
    `jobUID >= 0`, gives `<account>/` and everything in it to `jobUID` (dirs 0700,
    files 0600, gid unchanged) through `os.Root` and open descriptors (`Lchown` on
    symlinks): never `chown`/`chmod` by path. A planted symlink is re-owned as a
    link, not followed. Concurrent jobs of one account share the copy (reference
    count); they must pass the same `jobUID` (one shared job user in v1).
    `jobUID == -1` is today's behaviour: nothing is chowned.
  - `release` runs after the job's cgroup is empty. It is idempotent. The last
    release syncs the credentials back to the source, then deletes the copy. If the
    sync or the owner check fails, the copy is kept and the error returned.
  - **Owner rule.** Credential files and the directories owned by the daemon euid
    or, while acquired (and until the copy is gone), by the job uid are accepted.
    Anything else (other owner, symlink, non-regular file, mode other than 0600 /
    0700) is `ErrInsecure`: it blocks `Remove` and the last `release`, a next
    `Acquire` is refused, and it is reported: `Materializer.InsecureCount()` grows
    on every such event and `Materializer.Insecure()` lists the accounts that are
    blocked, with the last error. The daemon should log an alert when the count
    grows. A token the job refreshed in a job-owned file is synced, not deleted.
  - Reads are `O_NOFOLLOW|O_NONBLOCK`, regular files only with exactly one hard
    link, size-capped (`.credentials.json` 64 KiB, `.claude.json` 16 MiB). Writes
    (also the refresh write-back, which hands the new file to the job uid while a
    job holds the copy) are temp file + rename inside the `os.Root`.
  - **Handle chain.** The job-owned dirs are never opened by path as a whole. Run
    dir (root-owned) → `<account>` → `config`, each opened through the previous
    handle and checked: not a symlink, same device and inode as the `Lstat` before
    the open (a name swapped in between, even by `RENAME_EXCHANGE`, is refused), a
    directory, owner daemon or job uid, mode 0700. `OpenConfigRoot(account)` returns
    the `*os.Root` of `config` this way; the runtime's session links are made on it
    (`RuntimeConfig.ConfigRoot`, required with `JobUID`).
    `ReadConfigFile(account, name)` reads an allowlisted file the same way under the
    account's lock; the usage poller reads the access token through it.
  - **Hard links and bounds.** `handOver` refuses a regular file whose link count is
    not 1 (a job can hard-link a root-owned file into its tree) and does not chown
    symlinks; it is bounded (depth 16, 4096 entries per directory, 65536 in all):
    over a bound is `ErrInsecure` and the copy is kept. `CheckProtectedHardlinks()`
    reports an error unless `fs.protected_hardlinks` is 1; the daemon calls it at
    start when `job_user` is set.
  - **A job-written credentials file enters the source only as a refresh of the
    stored login.** Every identity member present in the stored file (top-level
    members except `claudeAiOauth`, and the `claudeAiOauth` members other than
    `accessToken`, `refreshToken`, `expiresAt`, `scopes`) must be present and equal;
    `expiresAt` must be later than the stored one and at most 30 days ahead. Else the
    file is not stored, the error is `ErrInsecure` (counted, copy kept, source
    unchanged). `FileSource` keeps the previous source file as `<file>.prev`.
  - **Daemon wiring** (done by `internal/daemon`, not in this package): replace
    `Prepare` at job start with `Acquire(ctx, account, jobUID)` (jobUID `-1` without
    `job_user`), keep `release` with the job, call it when the job's cgroup is empty
    (replaces the final `Sync` + `Remove`); log `InsecureCount()` growth as an alert.
    `EnsureRunDir` leaves an acquired account alone.
- **Run `Remove` and the last `Sync` only after the claude process has exited.**
  One mutex per account serialises SwapOS' own `Prepare`, `Sync` and `Remove`, but
  it cannot stop Claude Code from rewriting a token after the final `Sync`.

**Shared session store.** The store holds transcripts with account details, so
every directory the runtime creates in it (`<slug>`, `file-history`) and the
per-account `projects/` and `file-history/` parents are mode 0700, whatever the umask.
With a job user (ADR-0014, amends ADR-0004) the store and those directories belong to
the job uid, because the job writes its transcripts there (`RuntimeConfig.JobUID`;
unset keeps the daemon as owner). The daemon works on the store and on the config dir
only through an `os.Root` and descriptors opened with `O_NOFOLLOW`: a symlink planted
in `projects/`, `file-history/`, the store or the config dir is refused
(`ErrUnsafeStore`) and nothing is created or changed outside the tree. With a job
user, a missing config dir is an error (`Acquire` makes it), not created.

**Session locks** (one flock per session id) live in a root-only directory outside
the job-writable store: `RuntimeConfig.LockDir`, `<state_dir>/locks` in the daemon.
It is required when `JobUID` is set; unset it defaults to `<Store>/locks` as before.
A set `LockDir` must not be the store or inside it (symlinks resolved), must be owned
by the daemon euid and have mode exactly 0700; otherwise the job is refused
(`ErrUnsafeStore`), the directory is not repaired. The lock files are opened with
`O_NOFOLLOW`, regular files only, mode 0600.

## Usage

The policy needs `used_pct` and `resets_at` per window. `internal/account/usage`
keeps them current per account (ADR-0012). Three sources feed it, best first:

1. **Usage endpoint** (default for OAuth accounts). `GET /api/oauth/usage` with
   the account's access token from `.credentials.json` in its config dir. The
   token is read per request, never logged and never stored. An expired token
   or a setup token (`user:inference` only) is detected from the file and no
   request is sent; the account then shows usage unknown until the token is
   refreshed, by Claude Code in a job or by swaposd while the account is idle
   (see "Token refresh" below, ADR-0013). The config dir is filled from the
   credential store when swaposd starts and on every refresh pass (once a
   minute) for an idle account whose store has a login but whose config dir has
   no `.credentials.json` yet, or an older one: a login added or renewed while
   swaposd runs shows up in usage within one pass, without a job and without a
   restart. An account without a stored login gets no dir.
2. **Limit events** (always on). The synthetic `rate_limit` entry in a job
   transcript sets the named window (`five_hour` to `5h`, `seven_day` to
   `weekly`, `seven_day_<model>` to `weekly:<model>`; an unknown type sets both
   `5h` and `weekly`) to 100 % for 10 minutes, or until `resetsAt` (at most 7 days
   out) once a usage reading of 99 % or more confirms it (see Limits). Only a
   main-chain synthetic entry with a fresh timestamp counts, and swaposd passes
   events only for the job's own account, read from the job's own transcript.
   It is applied at once, is
   replaced by a newer poll for the windows that poll reports.
3. **Header probe** (opt-in). One 1-token request to a cheap model, reading
   the `anthropic-ratelimit-unified-*` headers. It spends quota, so it is off
   by default and only asked when the endpoint cannot answer. Turn it on in
   **`swaposd.yaml`** (`usage: {header_probe: true, header_probe_model: …}`,
   see [swaposd.md](swaposd.md)). It is not an `accounts.yaml` key: that file
   is the policy and, as everywhere in it, an unknown key is an error.

Cadence: one poll per account at most every 180 s (jitter plus or minus 10 %),
one request in flight per account. After a failure a source waits 30 s,
doubling to 10 min; after a 429 it waits `Retry-After` plus 15 min
(`Retry-After` 0 or missing: 15 min). Each source has its own backoff, so a
blocked endpoint does not stop the header probe. A failed poll keeps the last
good reading until it is older than `usage_stale_after` (15 min, then unknown)
or its window resets (then that window reads 0 % with no reset time).
`swapos account ls --refresh` asks for an immediate poll; it still waits 30 s
after the last attempt and honours any active block.

## Token refresh

An access token lives a few hours (8 observed with a subscription login on
2026-11-25; swaposd reads the stored expiry), and Claude Code refreshes it only
while it runs. An account without a job for a while would show "usage unknown". So swaposd
refreshes the token of an idle account shortly before it expires (ADR-0013,
amending ADR-0012). The endpoint is Claude Code's own
(`https://platform.claude.com/v1/oauth/token`); it is not part of the public API
documentation and can change. If it does, refreshing stops, accounts go back to
"usage unknown" and nothing else breaks.

**The hazard.** Every refresh returns a new access token and a new refresh token;
the one sent is replaced. The replaced one may be sent again within 30 s (to
recover a lost response); after that, using it revokes every token of the login.
So one login must have one refresher. SwapOS keeps one lineage: the refresh
updates the credential source and, if there is one, the run copy, in a single
critical section under the account's lock, after a `Sync` in the same section.

**Rules**, per account, checked by the daemon every 60 s:

- **Idle only.** No job process runs on the account and none is picked for it but
  not started yet (a pick that no job started on counts for up to 10 minutes). The
  account is left out of every pick while it is being refreshed, and `Prepare`
  waits for the lock, so a job never starts with the old token.
- **Only when needed.** The access token expires within 15 minutes or has
  expired; at most one attempt per account per 10 minutes. A login without
  `expiresAt` or without a refresh token (a setup token) is left alone; the
  missing refresh token is logged and audited once per change of the credentials,
  not on every pass.
- **Claude Code's lock directories.** While refreshing, SwapOS holds
  `<run dir>/<account>/config/.oauth_refresh.lock` and `<run dir>/<account>/config.lock` (mkdir
  based, as Claude Code does), so a stray Claude Code process cannot refresh at the
  same moment. A lock directory younger than 60 s that SwapOS did not make means
  Claude Code is active: nothing is done and the next pass tries again. An older
  one is stale and is taken over. Known limit: between removing a stale directory
  and making our own, a Claude Code process can take the lock itself (Claude
  Code's own lock library has the same race). The window is two calls long, and
  the real guard is that only idle accounts are refreshed under the account lock.
- **Only the token fields change.** `claudeAiOauth.accessToken`, `refreshToken`
  (when returned), `expiresAt` and `scopes` (when returned). Every other member
  is kept as it was; JSON keys come out in alphabetical order.
- **One call, one retry.** The request has a 30 s timeout and a 64 KiB response
  cap. Once the request was written, only a 4xx with a parseable OAuth error
  (for example `invalid_request`) proves the server left the token alone. Any
  other answer (5xx, 3xx, 408, 425, 429, a 4xx without an OAuth error, a 2xx we
  cannot use, a dropped connection, a timeout) may have rotated it, so the request
  is sent once more, at once, with the same refresh token, all within 30 s of the
  first send; never later. If that fails too, the account is marked
  `relogin_required` rather than risk a late replay that revokes the login.
- **Dead login.** `invalid_grant` or `invalid_client` (400/401) marks the account
  `relogin_required`. Failures before the request was written (DNS, connect, TLS)
  and 4xx OAuth errors keep the old credentials and wait 10 minutes.
- **Nothing is checked after the call that could have been checked before.** The
  new credentials are built once from a dummy response before the endpoint is
  called. A real response that still cannot be turned into credentials counts as
  lost.
- **New tokens that cannot be stored.** If the endpoint answered but the
  credential source could not be written, the new credentials are kept in memory,
  the account is marked `relogin_required` with the fingerprint of the replaced
  token (so it is never sent again, not even after a restart), and every pass
  first tries to store them without calling the endpoint. When that works the
  mark clears by itself and the account carries on. If the daemon stops before
  they are stored, they are lost and the account needs a new sign-in (the mark in
  the state file stays).
- **The token that was sent.** `relogin_required` records the fingerprint of the
  refresh token SwapOS actually sent (after the `Sync` under the lock), and the
  daemon also keeps it in memory, so a state file that cannot be written does not
  allow a second send in the same process.
- **No secrets.** Logs, the audit log and the API carry only the outcome
  (`refreshed`, `relogin_required`, `error: <class>`, ...) and times.

After a refresh the daemon asks the usage poller for one reading of the account;
the poller's usual spacing and blocks still apply.

**`refresh: false`.** Set it on an account whose login is also used outside
SwapOS (a laptop, another tool that reads the same credentials file). SwapOS must
be the only refresher of a lineage; two refreshers will log the account out. Such
an account still shows its token expiry in `swapos account ls`. `api_key`
accounts have nothing to refresh and reject `refresh: true`.

**`relogin_required`.** The account takes no new work and is never refreshed. The
mark is stored in `accounts-state.json` with the time and a SHA-256 of the dead
refresh token (never the token). To fix it:

1. Sign in again for that account with Claude Code and store the new
   `.credentials.json` in the credential source (`credentials_dir`, default
   `/var/lib/swapos/accounts/<account>/`, mode 0600).
2. The mark clears by itself on the next pass (within a minute) because the
   source now holds another refresh token. Or run
   `swapos account relogin-done <name>` to clear it at once.

`swapos account ls` shows the state in the TOKEN column: `ok`, `expires in N min`,
`expired`, `refreshing`, `relogin required`, `refresh off`. An account with a
running job shows `ok`: its job refreshes the login itself, and the stored expiry
lags until the job ends. `-` means the expiry is not known yet.

Every outcome except "not needed" (including `relogin_cleared` and
`relogin_done`) is appended to the account audit log
(`<state_dir>/audit/accounts.jsonl`) with the route `token-refresh`.

## The pool in swaposd

`internal/account/pool` joins the three packages above into the account picker
of the Claude Code runtime. It is on when `accounts_file` of `swaposd.yaml`
exists (default `/etc/swapos/accounts.yaml`; see [swaposd.md](swaposd.md)). If
the file does not exist, swaposd keeps using the one static `account:` of its
config, exactly as before. Both together are a startup error.

**Every start and resume.** The supervisor asks the pool for an account when it
starts a queued job, restarts one, or resumes one after a limit. The pool builds
the engine's table (usage from the poller; running sessions from the job store,
counting jobs in `running`, `stalled` and `overrun`; last use; drain; limits;
hysteresis memory) and the request (the job's session, project directory and
model, its current account and the time of its last switch). It calls
`account.Pick`, and then prepares the chosen account's config dir
(`creds.Materializer.Prepare`). If preparing fails, the account counts as
unavailable for 5 minutes and the pool picks again without it, at most 3 times;
then the job waits. A decision to wait is not an error: the job stays queued or
in `waiting_reset`, and the daemon's "no account available" warning names the
time the pool expects an account (when it knows it).

**Reason of a pick.** A job whose reset time is in the future and whose current
account the pool knows to be limited asks with `limit_hit`, which skips the
cooldown. A pending manual request (below) asks with `manual`, which also skips
it. Otherwise the cooldown applies.

**When a switch counts.** `Runtime.CanResume` asks the pool too, only to see
whether something is free. So a pick changes nothing by itself. It takes effect
when the supervisor next observes a process that was started after the pick,
running on that account (also one that has already ended, as a quick job has): the account's
last-use time is set, the account it left is remembered for hysteresis (per
window with a known reading: when, how full, when the window resets), the
session's cooldown starts, and the job gets the event

```
account.switch   from=main to=second reason=<why the engine chose it> chain=<strategies>
```

A first start on an account is not a switch and has no such event.

**Limits.** When a job's process hits a limit, swaposd reads the newest
`rate_limit` entry from the end of the job's own main transcript, only if it is
dated within the job's current process (`ParseLimitEvent`, ADR-0012; the file is
opened with `O_NOFOLLOW|O_NONBLOCK` and checked to be a regular file). A job
writes its own transcript, so the entry is **not trusted on its own**. A limit
read from a transcript suspends **that job** (the supervisor waits for the reset
the probe read, which the probe caps at **now + 7 days**); it limits the account
for everyone only as follows (ADR-0014 §5):

- The probe, handoff builder and context reader open job-written files with
  `O_RDONLY|O_NONBLOCK|O_NOFOLLOW` and fstat: a FIFO, symlink, device or
  directory is an error and never blocks. They read only the last **64 MiB** of a
  transcript (older bytes are skipped), at most 256 sub-agent files, and 64 KiB of
  a `.meta.json`.
- The event alone holds the job's account (never another) for **10 minutes**,
  the poller's copy of it too, and starts a usage refresh at once (it obeys the
  poller's spacing and backoff, so at most one poll per account per interval).
- A reading from a usage source (endpoint or header probe) taken after the event
  that shows one of its windows at **99 % or more** extends the hold to the
  event's reset time (at most 7 days). A reading that shows the windows below
  99 % ends the hold and drops the event.
- With **no usage source** enabled nothing can confirm the event: other jobs see
  the account limited for the 10 minutes only, never to the event's reset, and
  swaposd logs that. The job that wrote the entry is suspended by its own
  supervisor until the reset it read (capped at 7 days): its agent is stopped, and
  before that time it is resumed on another account only, never on this one
  (`docs/swaposd.md`, "Stopping, limits and runtime"). The same transcript
  entry, handed over again on later ticks, does not renew the hold.
- An event whose reset is more than 6 hours away while the account's latest
  reading for that window is below 50 % is logged as a warning.
- `swapos account unlimit <name>` drops the hold and the poller's events by
  hand.

A limit seen without such an entry is not recorded; the supervisor still waits
for the reset as before. After a job's process has exited, swaposd syncs the
account's config dir back to the credential store once per process (not on every
tick), so a token Claude Code refreshed is kept.

**Slots.** A pick that is not yet visible as a running session in the job store
holds its slot for up to 10 minutes, so two jobs placed in one tick cannot both
take the last slot of an account.

**Manual refresh.** `swapos account ls --refresh` and the refresh route are
limited to 4 per account and rolling hour (429 with `retry_after` beyond that),
on top of the poller's own 30 s spacing and blocks.

**Audit.** Every call of the routes that change something (drain, undrain,
unlimit, refresh, expires, switch), allowed or not, is appended as a JSON line to
`<state_dir>/audit/accounts.jsonl` (mode `0600`, directory `0700`, opened with
`O_NOFOLLOW`): time, route, account or job, the peer's uid and pid, status and
result. Without that log (it cannot be opened) the pool does not start.

**State file.** `swapos account drain|undrain` and `swapos account set --expires`
change the account for the running daemon and for later starts. They are kept in
`<state_dir>/accounts-state.json` (mode `0600`, written atomically), loaded when
swaposd starts and applied over `accounts.yaml`; the YAML file is never
rewritten. `expires_at` from the state file wins over the one in the YAML file
until it is cleared (`--expires none`). Entries for accounts that are no longer in
`accounts.yaml` are ignored. A state file that is a symlink, not a regular file
owned by the daemon's user with mode exactly `0600`, or not valid, stops the start: dropping a drain silently would put a drained account
back to work. Limits, last use and hysteresis memory are not persisted; they are
rebuilt from usage readings and new limit events after a restart.

**Manual switch.** `swapos switch <job-id> [account] [--strategy S]` asks that the
job's *next* start or resume tries that account first when it is eligible, or,
with only a strategy, picks with that chain instead of the configured one. It
does not touch a running process: the job moves when it is next started or
resumed (after a usage limit, a pause and resume, a restart or a context
handoff). If the requested account is not eligible then, the policy decides and
the request stays until a pick can use it (it is dropped after 24 hours, or
when the job is finished). A request is used up only by a real start on the
account it led to, not by a `CanResume` probe. Manual state of finished jobs
(requests, switch times, exit records) is dropped as the account table is read.

**Known limits.**

- Running sessions are not moved when their account reaches `hard_threshold`.
  They move when they hit the limit or are restarted. (The engine reports the
  trigger; acting on it for a live session needs a turn-boundary stop that the
  supervisor does not have yet.)
- Budgets (`budget.day_usd`, `month_usd`) need a spend ledger, which does not
  exist yet. The pool passes zero spend, so budgets never block an account.
  `api_key` accounts are still only used with `allow_paid: true`.
- A usage reading is only as good as its source: with no usable token and no
  header probe an account has unknown usage and ranks after known ones.

**Security.** Credentials stay in `creds` (ADR-0004); the API, the logs and the
CLI show account names, percentages, times and error classes, never a token, a
credentials path's content or the account profile. Limit events come from the
job's own transcript for the job's own account only.
