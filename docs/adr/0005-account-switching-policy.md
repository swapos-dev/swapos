# ADR-0005: Account switching policy — triggers, strategies, guards

- Status: accepted
- Date: 2026-11-23

## Context

ADR-0004 makes sessions movable between accounts. This ADR decides *when* SwapOS
moves work off an account and *which* account takes it. Users want the same kind
of control claude-swap offers and more: a threshold per account or for all of them,
preferring the quota that resets soonest, using up the subscription that expires
first, and so on.

Inputs per account, refreshed by a usage poller (default every 60 s, plus on every
limit event):

| Field | Source |
| --- | --- |
| `used_pct` for each window: `5h`, `weekly`, per-model weekly (e.g. `weekly:opus`) | provider usage endpoint; limit messages as fallback |
| `resets_at` per window | same |
| `expires_at` (subscription end / renewal date) | entered by the user (`swapos account set --expires`); provider value if one is exposed |
| `plan`, `kind` (`subscription` / `api_key` / `bedrock` …), `priority`, `tags` | account config |
| `running` (sessions on it now), `last_used_at` | swaposd |
| `budget` (API keys: money cap per day/month) and `spent` | config + usage ledger |

## Decision

A policy has three parts, evaluated by `swaposd`: **triggers** decide that an
account must be left (or must not take new work), **filters + a strategy** pick
the next account, **guards** keep the result stable and safe.

### 1. Triggers (when)

| Trigger | Meaning | Default |
| --- | --- | --- |
| `threshold` | `used_pct` of a window ≥ value. Set globally, per window, and overridable per account (e.g. account `work` 99 % on `5h`, 95 % on `weekly`) | `5h: 90`, `weekly: 95` |
| `hard_threshold` | Higher level at which running sessions are moved, not only new work | `5h: 98`, `weekly: 99` |
| `limit_hit` | Limit message / HTTP 429 from the provider (always on) | on |
| `model_limit` | Per-model weekly window of the model a session needs (e.g. Opus) | on |
| `expiry` | Account expires within N hours: stop giving it long tasks | `24h` |
| `schedule` | Time windows where an account is reserved or excluded (e.g. keep `personal` free 09:00–18:00) | none |
| `manual` | `swapos account drain <name>` / `swapos switch <name>` | — |

Two levels on purpose: at the soft `threshold` the account stops taking **new**
sessions and sub-agents, and running sessions finish their current turn; at
`hard_threshold` or `limit_hit`, running sessions are checkpointed and resumed on
another account (ADR-0004). Switches happen only at a turn boundary, never in the
middle of a tool call.

### 2. Filters (who is eligible)

Applied before any strategy: not over its own threshold on any window; has quota
for the needed model; not expired; inside its schedule; under its concurrency cap
(default 3 running sessions); allowed for this project (`pin`/`exclude` per
project); `kind` allowed (API keys only if `allow_paid: true` and under `budget`).

### 3. Strategies (which one)

| Strategy | Picks the eligible account that … | Typical use |
| --- | --- | --- |
| `best` | has the most quota left (weighted mix of `5h` and `weekly` headroom) | default, balanced |
| `reset-soonest` | has the earliest `resets_at` for a chosen window: `5h`, `weekly` or `any` | use quota that is about to renew anyway |
| `expiring-first` | has the earliest `expires_at` | burn a subscription before it lapses |
| `fill-first` | is first in `priority` order, until its threshold | keep other accounts untouched |
| `next-available` | follows `priority` order, skipping limited ones | simple rotation with a fixed order |
| `round-robin` | was used least recently | spread load evenly |
| `cost-aware` | costs least: subscriptions first, then API keys by price within budget | mixed subscriptions + API keys |

Strategies can be chained as ordered tie-breakers, for example
`expiring-first → reset-soonest(weekly) → best`: the first strategy decides;
if two accounts are equal within a tolerance, the next one decides.

### 4. Guards

- **Hysteresis:** an account that was switched away from becomes eligible again only
  below `threshold - 5` points or after its window resets, so work does not
  bounce between accounts.
- **Cooldown:** at most one switch per session per 2 minutes, except on `limit_hit`.
- **Reserve:** optional per-account headroom kept for interactive use
  (e.g. `reserve: 10%` on the desktop account).
- **Per-session lock** (ADR-0004): one account per session at a time.
- **No eligible account:** wait for the earliest reset, probe it, then resume;
  notify the user with the reset time. Never fall through to paid API keys unless
  `allow_paid` is set.
- **Dry run:** `swapos policy test` shows which account each rule would pick now,
  with the reason, without switching.

### 5. Configuration

Global policy with per-account and per-project overrides, in
`/etc/swapos/accounts.yaml` (credentials live in OpenBao, never in this file):

```yaml
policy:
  strategy: [expiring-first, reset-soonest:weekly, best]
  threshold:      { 5h: 90, weekly: 95 }
  hard_threshold: { 5h: 98, weekly: 99 }
  expiry_warning: 24h
  concurrency: 3
  allow_paid: false

accounts:
  - name: main
    kind: subscription
    priority: 1
    threshold: { 5h: 99 }          # override for this account only
    reserve: 10%
    expires_at: 2026-12-18
  - name: spare
    kind: subscription
    priority: 2
    expires_at: 2026-12-16
  - name: api
    kind: api_key
    budget: { month_usd: 50 }

projects:
  - match: "firmware/*"
    pin: [main]                    # only this account
```

CLI: `swapos account ls` (usage, resets, expiry, running sessions),
`swapos switch [--strategy …] [name]`, `swapos account drain <name>`,
`swapos policy test`, `swapos policy set …`. The TUI and web UI show the same
table and every switch decision with its reason in the audit log.

## Consequences

- One policy engine for proactive and reactive switching; strategies are small
  pure functions over the account table, so they are unit-testable with fixed
  inputs (no provider calls in tests).
- `expires_at` usually has to be entered by hand; SwapOS reminds the user when it
  is missing for a subscription account.
- The usage poller costs a request per account per minute; it must back off on
  errors and never send a model request just to read usage unless the user opts in.
- Multi-subscription pooling stays opt-in and off by default (provider terms).
