# ADR-0012: Where account usage comes from

- Status: accepted (2026-11-24)
- Date: 2026-11-24
- Amends: ADR-0005 (poll cadence, usage inputs)

## Context

ADR-0005 needs `used_pct` and `resets_at` for the `5h`, `weekly` and per-model
weekly windows of every account, refreshed "every 60 s". Claude Code shows the
same numbers in `/usage`; it reads them from an OAuth endpoint that is not part
of the public API documentation. We looked at how claude-swap (cswap, MIT) does
it, since it has run this in practice for months. Its findings, in short:

- `GET https://api.anthropic.com/api/oauth/usage` with the account's OAuth access
  token (`Authorization: Bearer …`, `anthropic-beta: oauth-2025-04-20`) returns
  `five_hour` and `seven_day` with `utilization` (percent) and `resets_at`
  (ISO 8601), plus per-model weekly limits.
- The endpoint needs the `user:profile` scope. A `claude setup-token` token
  (`user:inference` only) gets no answer.
- It enforces a request budget on non-first-party clients: about 28–30 requests
  per trailing hour per account. A burst blocks the account for up to an hour,
  and `Retry-After` is accurate but re-blocks often if honoured exactly.
  cswap polls at most once per 180 s per account and serves cached readings
  from a shared store to every surface.
- Inference responses carry the same numbers in
  `anthropic-ratelimit-unified-{5h,7d}-{utilization,reset}` headers
  (utilization as a 0–1 fraction, reset as epoch seconds), and
  `anthropic-ratelimit-unified-status: rejected` on a limit. cswap reads them
  from a 1-token Haiku request, opt-in, because it spends quota.
- Access tokens expire; cswap refreshes them itself with the refresh token.

## Decision

Usage readings come from three sources, best first. Every reading records its
source and time; the policy engine treats a reading older than
`usage_stale_after` (15 min) as unknown.

1. **Usage endpoint (default for OAuth accounts).** `swaposd` reads the access
   token from the account's materialised config dir (never logs it, never
   stores it elsewhere) and calls the endpoint with `User-Agent: swapos/<ver>`.
   Cadence: at most once per 180 s per account (not 60 s as ADR-0005 said), one
   in-flight request per account, jitter ±10 %. On 429: wait `Retry-After` plus
   a 15 min margin (`Retry-After: 0` = saturated: wait 15 min); other errors:
   exponential backoff 30 s → 10 min. A failed poll keeps the last good reading
   until it goes stale or its window resets.
2. **Limit events (always on, passive).** The synthetic `rate_limit` entry in a
   job's transcript (ADR-0004 spike 2: `quotaLimits.resetsAt`,
   `rateLimitType`) marks the window as 100 % until `resetsAt`. It overrides an
   older endpoint reading.
3. **Header probe (opt-in, `usage.header_probe: false`).** For accounts the
   endpoint cannot read (setup tokens): one 1-token request to the cheapest
   model and the `anthropic-ratelimit-unified-*` headers. It spends quota,
   which ADR-0005 allows only by opt-in.

Expired access tokens: `swaposd` does **not** refresh tokens in this ADR. An
idle account with an expired token shows "usage unknown" until Claude Code
refreshes it during the next job on that account. Refreshing outside Claude
Code rotates the refresh token under a running process and needs its own
decision (follow-up).

The endpoint is undocumented and can change or disappear. Its client is one
small adapter behind a `UsageSource` interface; when it breaks, sources 2 and
3 keep the pool working, with less foresight.

## Consequences

- At most 20 requests per hour per account, under the measured budget, with
  room for a manual `swapos account ls --refresh`.
- ADR-0005's "every 60 s" becomes "at most every 180 s".
- Pooling stays opt-in (`pool.enabled: false`), as ADR-0005 says.
- No model request is sent to read usage unless the user turns the header
  probe on.
