package pool

import (
	"context"
	"fmt"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/job"
)

// Token refresh of idle accounts (ADR-0013).
//
// The pass below runs every RefreshInterval. For an account it needs, all at
// once: refresh enabled, not drained, not marked relogin_required, no running
// job, no job picked for it but not yet started, no pick in flight, not
// attempted in the last MinRefreshSpacing. It then marks the account as
// "refreshing" (the engine leaves it out, so no pick can choose it) and calls
// creds.Materializer.RefreshIfNeeded, which holds the account's lock: Prepare,
// the only way a job gets its credentials, waits for it and then sees the new
// token.

const (
	// RefreshInterval is how often the daemon runs the refresh pass.
	RefreshInterval = 60 * time.Second
	// MinRefreshSpacing is the least time between two refresh attempts of one account.
	MinRefreshSpacing = 10 * time.Minute
	// refreshCallTimeout bounds one RefreshIfNeeded (it holds the lock for about 40 s at most).
	refreshCallTimeout = 50 * time.Second
	// pollAfterRefreshTimeout bounds the usage poll that follows a refresh.
	pollAfterRefreshTimeout = 15 * time.Second
)

// TokenRefresher is what the pool needs from *creds.Materializer for refreshing.
type TokenRefresher interface {
	Inspect(ctx context.Context, account string) (creds.TokenInfo, error)
	RefreshIfNeeded(ctx context.Context, account string, ep creds.TokenEndpoint, now time.Time) (creds.RefreshResult, error)
	// FlushPending stores tokens an earlier refresh obtained but could not store
	// (no endpoint call); pending is true while they are still unsaved.
	FlushPending(ctx context.Context, account string) (pending bool, err error)
	// EnsureRunDir materializes the account's config dir when the source has a
	// login the dir lacks (no endpoint call, nothing created without a login).
	EnsureRunDir(ctx context.Context, account string) (wrote bool, err error)
}

// Audit outcomes besides the creds.Outcome values.
const (
	// OutcomeReloginCleared: the source credentials carry another refresh
	// token, so the relogin_required mark was dropped.
	OutcomeReloginCleared = "relogin_cleared"
	// OutcomeReloginDone: the operator cleared the mark by hand.
	OutcomeReloginDone = "relogin_done"
)

func (p *Pool) refreshOn() bool {
	return p.o.Refresher != nil && p.o.TokenEndpoint != nil
}

// RunTokenRefresh runs RefreshTokens every RefreshInterval until ctx is done.
// It returns at once when token refresh is not configured.
func (p *Pool) RunTokenRefresh(ctx context.Context) {
	if !p.refreshOn() {
		return
	}
	t := time.NewTicker(RefreshInterval)
	defer t.Stop()
	for {
		p.RefreshTokens(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReloginDone clears the relogin_required mark of an account by hand (the
// operator signed in again). It is idempotent.
func (p *Pool) ReloginDone(name string) error {
	var had bool
	var fp string
	err := p.setState(name, func(s *accountState) {
		had = s.Relogin != nil
		if had {
			fp = s.Relogin.Fingerprint
		}
		s.Relogin = nil
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.lastRefresh, name)
	// The operator overrides the block, also the in-memory one.
	delete(p.dead, fp)
	delete(p.persistMarked, name)
	p.mu.Unlock()
	if had {
		p.audit(name, OutcomeReloginDone, "")
		p.log.Info("relogin_required cleared by the operator", "account", name)
	}
	return nil
}

func (p *Pool) audit(name, outcome, detail string) {
	if p.o.Audit != nil {
		p.o.Audit(name, outcome, detail)
	}
}

// RefreshTokens runs one refresh pass over every configured account.
func (p *Pool) RefreshTokens(ctx context.Context) {
	if !p.refreshOn() {
		return
	}
	p.mu.Lock()
	cfg := p.cfg
	p.mu.Unlock()
	for _, a := range cfg.Accounts {
		if ctx.Err() != nil {
			return
		}
		if a.Kind == account.KindAPIKey {
			continue
		}
		p.refreshOne(ctx, a.Name, a.RefreshEnabled())
	}
}

// runningOn reports whether a job process is counted on the account.
func runningOn(jobs []*job.Job, name string) bool {
	for _, x := range jobs {
		if x.Account == name && (x.State == job.Running || x.State == job.Stalled || x.State == job.Overrun) {
			return true
		}
	}
	return false
}

// markRelogin records that the refresh token with this fingerprint must never be
// sent again: in memory (so it holds even if the state file cannot be written)
// and in the state file (so it holds after a restart).
func (p *Pool) markRelogin(name, fp string) {
	at := p.clk.Now().UTC().Format(time.RFC3339)
	p.mu.Lock()
	if fp != "" {
		p.dead[fp] = true
	}
	p.mu.Unlock()
	if err := p.setState(name, func(s *accountState) { s.Relogin = &reloginState{At: at, Fingerprint: fp} }); err != nil {
		p.log.Error("cannot save relogin_required; the token stays blocked until the daemon restarts", "account", name, "error", err)
	}
}

func (p *Pool) refreshOne(ctx context.Context, name string, enabled bool) {
	// Tokens an earlier refresh obtained but could not store come first.
	pending, ferr := p.o.Refresher.FlushPending(ctx, name)
	if ferr != nil {
		p.log.Warn("token refresh: pending credentials not fully saved", "account", name, "pending", pending, "error", ferr)
	}

	// What the source holds now (file read, outside the lock).
	info, ierr := p.o.Refresher.Inspect(ctx, name)

	p.mu.Lock()
	if ierr == nil {
		p.tokenExp[name] = info.ExpiresAt
		if info.HasRefresh {
			delete(p.noRT, name)
		}
	}
	rel := p.persisted[name].Relogin
	flushed := p.persistMarked[name] && !pending
	p.mu.Unlock()

	if rel != nil {
		if !flushed && (ierr != nil || info.RefreshPrint == rel.Fingerprint) {
			return // still the dead login (or unreadable): leave it alone
		}
		// The new tokens were stored after all, or a re-login (another refresh
		// token) is in the source.
		if err := p.setState(name, func(s *accountState) { s.Relogin = nil }); err != nil {
			p.log.Warn("cannot clear relogin_required", "account", name, "error", err)
			return
		}
		p.mu.Lock()
		delete(p.lastRefresh, name)
		if flushed {
			// The stored tokens are live. If the server did not rotate the
			// refresh token, the source still holds the old one and it is usable;
			// if it did, the old one stays blocked, since sending a rotated token
			// again could make the server revoke the new login too.
			if info.RefreshPrint == rel.Fingerprint {
				delete(p.dead, rel.Fingerprint)
			}
			delete(p.persistMarked, name)
		}
		p.mu.Unlock()
		p.audit(name, OutcomeReloginCleared, "")
		p.log.Info("account credentials stored or changed; relogin_required cleared", "account", name)
	}
	if ierr == nil {
		p.materializeIdle(ctx, name)
	}
	if !enabled || ierr != nil {
		if ierr != nil {
			p.log.Debug("token refresh: cannot read the account's credentials", "account", name, "error", ierr)
		}
		return
	}
	p.mu.Lock()
	dead := p.dead[info.RefreshPrint] && info.RefreshPrint != ""
	p.mu.Unlock()
	if dead {
		// This refresh token was sent before and must not be sent again; the
		// state file did not get the mark (or lost it): write it again.
		p.markRelogin(name, info.RefreshPrint)
		return
	}

	// Claim the account: idle and not being picked, atomically with the mark
	// that keeps the engine from choosing it.
	p.mu.Lock()
	now := p.clk.Now()
	switch {
	case p.persisted[name].Relogin != nil, p.persisted[name].Drained,
		p.refreshing[name], p.picking[name] > 0, p.pendingOnLocked(name, now),
		!p.lastRefresh[name].IsZero() && now.Sub(p.lastRefresh[name]) < MinRefreshSpacing:
		p.mu.Unlock()
		return
	}
	p.refreshing[name] = true
	p.mu.Unlock()

	// Only now look at the job store: a job that started after the pending
	// check above is visible in it (its pending entry is dropped only once the
	// store shows it running), and no new pick can choose the account.
	jobs, err := p.o.Jobs(ctx)
	if err != nil || runningOn(jobs, name) {
		p.mu.Lock()
		delete(p.refreshing, name)
		p.mu.Unlock()
		if err != nil {
			p.log.Warn("token refresh: cannot list jobs", "account", name, "error", err)
		}
		return
	}

	// Not tied to ctx: a daemon shutdown must not abort a request whose
	// response would then be lost (the replaced token would be unusable).
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshCallTimeout)
	res, rerr := p.o.Refresher.RefreshIfNeeded(rctx, name, p.o.TokenEndpoint, p.clk.Now())
	cancel()
	out := res.Outcome

	p.mu.Lock()
	delete(p.refreshing, name)
	switch out {
	case creds.OutcomeNotNeeded, creds.OutcomeBusy:
		// nothing reached the endpoint; look again next pass
	default:
		p.lastRefresh[name] = p.clk.Now()
	}
	p.mu.Unlock()

	switch out {
	case creds.OutcomeNotNeeded:
		return
	case creds.OutcomeRefreshed:
		detail := ""
		if rerr != nil {
			detail = "warning: " + oneLine(rerr.Error())
			p.log.Warn("token refreshed, but not everything was written", "account", name, "error", rerr)
		} else {
			p.log.Info("token refreshed", "account", name)
		}
		p.audit(name, string(out), detail)
		if ni, err := p.o.Refresher.Inspect(ctx, name); err == nil {
			p.mu.Lock()
			p.tokenExp[name] = ni.ExpiresAt
			p.mu.Unlock()
		}
		p.pollAfterRefresh(ctx, name)
	case creds.OutcomeReloginRequired:
		// the token that was actually sent, not the one seen before the lock
		p.markRelogin(name, firstNonEmpty(res.SentFingerprint, info.RefreshPrint))
		p.log.Warn("account needs a new sign-in (relogin_required); it takes no work until its credentials change", "account", name)
		p.audit(name, string(out), "")
	case creds.OutcomePersistPending:
		// New tokens exist but are unsaved: the old refresh token is dead, so it
		// is blocked (also across a restart) until the new ones are stored.
		p.markRelogin(name, firstNonEmpty(res.SentFingerprint, info.RefreshPrint))
		p.mu.Lock()
		p.persistMarked[name] = true
		p.mu.Unlock()
		p.log.Error("token refreshed but the new credentials could not be stored; they are kept in memory and stored on the next pass", "account", name, "class", "persist_pending")
		p.audit(name, string(out), "")
	case creds.OutcomeFailed:
		class := creds.RefreshErrorClass(rerr)
		p.log.Warn("token refresh failed; credentials unchanged", "account", name, "class", class)
		p.audit(name, "error: "+class, "")
	case creds.OutcomeNoRefreshToken:
		// Said once per credential change, not every 10 minutes.
		marker := fmt.Sprintf("%d", info.ExpiresAt.UnixMilli())
		p.mu.Lock()
		seen := p.noRT[name] == marker
		p.noRT[name] = marker
		p.mu.Unlock()
		if !seen {
			p.log.Info("token refresh skipped: the login has no refresh token", "account", name)
			p.audit(name, string(out), "")
		}
	default: // busy
		p.log.Info("token refresh skipped", "account", name, "outcome", string(out))
		p.audit(name, string(out), "")
	}
}

// claimIdle marks the account as "refreshing" (no pick can choose it) when it
// is idle: no pick in flight, no job picked but not started, no running job.
// release must be called when it returns true.
func (p *Pool) claimIdle(ctx context.Context, name string) (release func(), ok bool) {
	p.mu.Lock()
	if p.persisted[name].Relogin != nil || p.refreshing[name] || p.picking[name] > 0 || p.pendingOnLocked(name, p.clk.Now()) {
		p.mu.Unlock()
		return nil, false
	}
	p.refreshing[name] = true
	p.mu.Unlock()
	release = func() {
		p.mu.Lock()
		delete(p.refreshing, name)
		p.mu.Unlock()
	}
	jobs, err := p.o.Jobs(ctx)
	if err != nil || runningOn(jobs, name) {
		release()
		return nil, false
	}
	return release, true
}

// materializeIdle puts the account's login into its config dir when the source
// has one and the dir lacks it, so the usage poller sees the token without a
// job having run and without a restart. Only for an idle account; it never
// calls the token endpoint. Errors are logged once per distinct message.
func (p *Pool) materializeIdle(ctx context.Context, name string) {
	release, ok := p.claimIdle(ctx, name)
	if !ok {
		return
	}
	mctx, cancel := context.WithTimeout(ctx, refreshCallTimeout)
	wrote, err := p.o.Refresher.EnsureRunDir(mctx, name)
	cancel()
	release()
	if err != nil {
		msg := oneLine(err.Error())
		p.mu.Lock()
		seen := p.matErr[name] == msg
		p.matErr[name] = msg
		p.mu.Unlock()
		if !seen {
			p.log.Warn("cannot put the account's login into its config dir", "account", name, "error", msg)
		}
		return
	}
	p.mu.Lock()
	delete(p.matErr, name)
	p.mu.Unlock()
	if wrote {
		p.log.Info("account config dir materialized from its stored login", "account", name)
		p.pollAfterRefresh(ctx, name)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// pendingOnLocked reports a job picked for the account that has not started.
func (p *Pool) pendingOnLocked(name string, now time.Time) bool {
	for _, pd := range p.pend {
		if pd.account == name && now.Sub(pd.at) < pendingTTL {
			return true
		}
	}
	return false
}

// pollAfterRefresh asks the poller for one reading of the account (ADR-0012
// spacing and blocks still apply).
func (p *Pool) pollAfterRefresh(ctx context.Context, name string) {
	if p.o.Poller == nil || !p.o.Poller.HasSources() {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, pollAfterRefreshTimeout)
	defer cancel()
	if err := p.o.Poller.Refresh(pctx, name); err != nil {
		p.log.Debug("usage poll after token refresh did not run", "account", name, "error", fmt.Sprint(err))
	}
}
