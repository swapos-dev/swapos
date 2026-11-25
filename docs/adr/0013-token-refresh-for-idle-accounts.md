# ADR-0013: Token refresh for idle accounts

- Status: accepted; amended by ADR-0014 (run copy owner, lock paths)
- Date: 2026-11-24
- Amends: ADR-0012 ("swaposd does not refresh tokens")

## Context

ADR-0012 reads account usage from the OAuth usage endpoint with the account's
access token. Access tokens are short-lived: 8 hours as observed with a
subscription login on 2026-11-25 (this ADR first said about an hour). swaposd
relies on the stored expiry, not on a fixed lifetime. Claude Code refreshes tokens only
while it runs, so an account that has no job for a while shows "usage unknown",
and the ADR-0005 policy cannot rank it well. ADR-0012 left refreshing out because
of one hazard, which the OAuth reference states precisely:

- Every refresh returns a new access token **and a new refresh token**; the one
  sent is replaced.
- The replaced refresh token may be sent once more within 30 s (to recover a lost
  response). After 30 s, using it **revokes every token of that login**.

So two copies of one login that refresh independently will, sooner or later,
log the account out. SwapOS keeps credentials in a `creds.Source` (ADR-0012 /
SWAPOS-16) and materialises a run copy per account for jobs; Claude Code
refreshes the run copy in place, and `Materializer.Sync` copies the newer one
back. claude-swap (MIT) has refreshed idle accounts in practice for months with
the same endpoint; it holds Claude Code's own lock directories while writing and
quarantines a login whose refresh token is dead.

Endpoint (Claude Code's public client, as used by Claude Code and claude-swap):
`POST https://platform.claude.com/v1/oauth/token`, JSON
`{"grant_type":"refresh_token","refresh_token":…,"client_id":"9d1c250a-e61b-44d9-88ed-5944d1962f5e"}`;
the response has `access_token`, `expires_in`, optionally `refresh_token` and
`scope`. It is not part of the public API documentation and can change.

## Decision

`swaposd` refreshes the access token of an **idle** account shortly before it
expires, under these rules:

1. **One lineage.** The refresh updates the `Source` and, if it exists, the run
   copy, in one critical section under the Materializer's per-account lock, and
   only after a `Sync` in the same section (so a token Claude Code refreshed is
   never overwritten by an older one).
2. **Idle only.** No job process may be running on the account, and no job may
   be picked for it but not yet started. Holding the per-account lock across the
   refresh keeps a job from starting with the old token. While refreshing,
   SwapOS also holds Claude Code's own lock directories in the run copy
   (`<config>/.oauth_refresh.lock`, `<config>.lock`, mkdir-based), so a stray
   Claude Code process cannot refresh at the same moment.
3. **Only when needed.** Refresh when the access token expires within 15 min (or
   has expired), at most once per account per 10 min, and only for accounts in
   the pool with `refresh` enabled.
4. **Owned credentials only.** `accounts.yaml` gets `refresh: true|false` per
   account (default `true`). Set it to `false` when the same login is also used
   outside SwapOS (a laptop, another tool reading the same file): SwapOS must be
   the only refresher of a lineage.
5. **Failure handling.**
   - `invalid_grant` / `invalid_client`: the lineage is dead. The account is
     marked `relogin_required`, is never picked, and is never refreshed again
     until its credentials change (a re-login). `swapos account ls` shows it.
   - Transport error after the request was sent (response lost): retry **once**,
     immediately, with the same refresh token, inside the 30 s window; never
     later. If that also fails, mark `relogin_required` rather than risk a late
     replay that revokes the login.
   - Other errors (DNS, 5xx before a response): keep the old credentials, back
     off, usage stays "unknown" as today.
6. **No secrets in logs or the API.** Only the outcome (`refreshed`,
   `relogin_required`, `error: <class>`) and times are logged and audited.

## Consequences

- The pool sees usage for every account, not only recently used ones.
- A login shared with a tool outside SwapOS needs `refresh: false`; the docs
  state it next to the account config.
- The adapter is one small file behind an interface; when the endpoint changes,
  refresh stops (accounts go back to "usage unknown"), nothing else breaks.
