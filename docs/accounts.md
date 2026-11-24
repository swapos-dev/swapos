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
