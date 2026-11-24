# accounts.yaml and the account switching policy

`/etc/swapos/accounts.yaml` tells `swaposd` which accounts exist and when work
moves between them. The rules are in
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

- `Prepare` creates `<RunDir>/<account>` (0700) and writes the files (0600). With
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
- `Remove` runs `Sync`, then deletes the run dir. The dir is kept and an error
  returned while the run-dir credentials differ from the source and could not be
  stored (invalid, identity mismatch, store failure). One exception: a file the
  job made insecure (chmod, symlink, foreign owner) does not block the delete when
  the credentials are unreadable or equal to the source. `Discard` deletes the
  run dir without syncing; it is the explicit way out after `ErrIdentity` or a
  broken token.
- **Run `Remove` and the last `Sync` only after the claude process has exited.**
  One mutex per account serialises SwapOS' own `Prepare`, `Sync` and `Remove`, but
  it cannot stop Claude Code from rewriting a token after the final `Sync`.

**Shared session store.** The store holds transcripts with account details, so
every directory the runtime creates in it (`<slug>`, `file-history`, `locks`) and the
per-account `projects/` and `file-history/` parents are mode 0700, whatever the umask.

## Usage

The policy needs `used_pct` and `resets_at` per window. `internal/account/usage`
keeps them current per account (ADR-0012). Three sources feed it, best first:

1. **Usage endpoint** (default for OAuth accounts). `GET /api/oauth/usage` with
   the account's access token from `.credentials.json` in its config dir. The
   token is read per request, never logged and never stored. An expired token
   or a setup token (`user:inference` only) is detected from the file and no
   request is sent; the account then shows usage unknown until Claude Code
   refreshes the token in its next job. swaposd does not refresh tokens.
2. **Limit events** (always on). The synthetic `rate_limit` entry in a job
   transcript sets the named window (`five_hour` to `5h`, `seven_day` to
   `weekly`, `seven_day_<model>` to `weekly:<model>`; an unknown type sets both
   `5h` and `weekly`) to 100 % until `resetsAt` (at most 8 days out). Only a
   main-chain synthetic entry with a fresh timestamp counts, and swaposd passes
   events only for the job's own account, read from the job's own transcript.
   It is applied at once, is
   replaced by a newer poll for the windows that poll reports, and holds until
   its reset, not only for `usage_stale_after`.
3. **Header probe** (opt-in, `usage.header_probe: true`). One 1-token request
   to a cheap model, reading the `anthropic-ratelimit-unified-*` headers. It
   spends quota, so it is off by default and only asked when the endpoint
   cannot answer.

Cadence: one poll per account at most every 180 s (jitter plus or minus 10 %),
one request in flight per account. After a failure a source waits 30 s,
doubling to 10 min; after a 429 it waits `Retry-After` plus 15 min
(`Retry-After` 0 or missing: 15 min). Each source has its own backoff, so a
blocked endpoint does not stop the header probe. A failed poll keeps the last
good reading until it is older than `usage_stale_after` (15 min, then unknown)
or its window resets (then that window reads 0 % with no reset time).
`swapos account ls --refresh` asks for an immediate poll; it still waits 30 s
after the last attempt and honours any active block.
