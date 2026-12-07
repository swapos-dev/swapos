package pool

import (
	"context"
	"fmt"
	"time"

	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
)

// A limit event is text in a transcript the job itself can write, so it is not
// trusted on its own: a job could park its account for days (ADR-0014 §5: the
// event suspends that job only; the account is limited for everyone only when a
// usage source confirms, so each event schedules an immediate usage poll, which
// obeys the poller's own spacing and backoff). The pool holds an
// account for unconfirmedHold on the event alone, asks the poller for a fresh
// reading, and extends the hold to the event's reset only when a usage source
// reports the window at corroboratePct or more. A reading below that clears it.
// With no usage source there is nothing to check against: the full reset time
// is kept (and logged).
const (
	unconfirmedHold = 10 * time.Minute
	corroboratePct  = 99.0
	// A reset further away than suspiciousReset while the account's own reading
	// says suspiciousBelowPct or less is logged as a warning.
	suspiciousReset    = 6 * time.Hour
	suspiciousBelowPct = 50.0
	refreshTimeout     = 15 * time.Second
)

// limitHold is the pool's record of a limit event for an account.
type limitHold struct {
	until   time.Time // the event's reset, at most 7 days out
	windows []string  // the policy windows the event limits
	at      time.Time // when the event was recorded
	full    bool      // hold until `until`: corroborated, or nothing to check against
}

func (h *limitHold) effective() time.Time {
	if h.full {
		return h.until
	}
	return minTime(h.until, h.at.Add(unconfirmedHold))
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// holdUntilLocked is when the account's limit hold ends; zero if none.
func (p *Pool) holdUntilLocked(name string) time.Time {
	if h := p.holds[name]; h != nil {
		return h.effective()
	}
	return time.Time{}
}

// reconcileLocked compares the holds with the latest source readings: a reading
// taken after the event that shows one of its windows at corroboratePct or more
// makes the hold last until the event's reset; one that shows only lower values
// ends the hold and drops the poller's copy of the event. Elapsed holds go.
func (p *Pool) reconcileLocked(now time.Time) {
	for name, h := range p.holds {
		if !h.effective().After(now) {
			delete(p.holds, name)
			continue
		}
		if p.o.Poller == nil || !p.o.Poller.HasSources() {
			continue
		}
		base := p.o.Poller.Base(name)
		if base.FetchedAt.IsZero() || !base.FetchedAt.After(h.at) {
			continue
		}
		reported, high := 0, false
		for _, w := range h.windows {
			if wu, ok := base.Windows[w]; ok {
				reported++
				high = high || wu.UsedPct >= corroboratePct
			}
		}
		switch {
		case reported == 0:
		case high:
			if !h.full {
				h.full = true
				p.log.Info("limit event corroborated by a usage reading: account held until its reset", "account", name, "until", h.until)
			}
		default:
			delete(p.holds, name)
			p.o.Poller.ClearLimit(name, h.windows...)
			p.log.Info("usage reading is below the limit: limit event dropped", "account", name, "windows", h.windows)
		}
	}
}

// Limited records that the job's account hit a usage limit. ev must come from
// claude.ParseLimitEvent on the job's own main transcript, for the account the
// job ran on (ADR-0012; see daemon.exitProbe). Because a job can write such an
// entry itself, the event alone holds the account for 10 minutes and starts a
// usage refresh; a source reading of 99 % or more for the window extends the
// hold to ev.ResetsAt (at most 7 days), a lower reading ends it. Without a usage
// source nothing confirms the event, so other jobs see the account limited for
// at most those 10 minutes (the job that wrote it is suspended by its own
// supervisor until the reset).
func (p *Pool) Limited(name string, ev claude.LimitEvent) error {
	p.mu.Lock()
	if _, ok := p.cfg.Account(name); !ok {
		p.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
	}
	now := p.clk.Now()
	if !ev.ResetsAt.After(now) {
		p.mu.Unlock()
		return nil
	}
	// The supervisor hands over the same transcript entry on every tick. An entry
	// already taken must not renew the 10-minute hold, or one forged line would
	// keep the account limited for everyone for as long as the job lives.
	if !ev.At.IsZero() {
		if p.eventAt[name].Equal(ev.At) {
			p.mu.Unlock()
			return nil
		}
		p.eventAt[name] = ev.At
	}
	p.limitSeen[name] = now
	until := minTime(ev.ResetsAt, now.Add(maxLimitHorizon))
	windows := usage.LimitWindows(ev.RateLimitType)
	sources := p.o.Poller != nil && p.o.Poller.HasSources()

	if sources && until.After(now.Add(suspiciousReset)) {
		base := p.o.Poller.Base(name)
		for _, w := range windows {
			if wu, ok := base.Windows[w]; ok && wu.UsedPct < suspiciousBelowPct {
				p.log.Warn("limit event resets far out but the account's own usage is low: not trusted without a reading",
					"account", name, "window", w, "used_pct", wu.UsedPct, "resets_at", until)
			}
		}
	}
	if old := p.holds[name]; old == nil || !old.full || !old.until.After(until) {
		// Never "full" here: only a usage reading confirms (reconcileLocked).
		p.holds[name] = &limitHold{until: until, windows: windows, at: now}
	}
	if !sources {
		p.log.Info("limit event held for other jobs only briefly: no usage source to confirm it", "account", name, "hold", unconfirmedHold)
	}
	p.mu.Unlock()

	if p.o.Poller == nil {
		return nil
	}
	pev := ev
	// The poller's copy is short too, with or without a source.
	pev.ResetsAt = minTime(until, now.Add(unconfirmedHold))
	err := p.o.Poller.Limit(name, pev)
	if sources {
		p.spawn(func() {
			ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
			defer cancel()
			if err := p.o.Poller.Refresh(ctx, name); err != nil {
				p.log.Debug("usage refresh after a limit event did not run", "account", name, "error", usage.ErrorClass(err))
			}
		})
	}
	return err
}

// LimitContradicted implements claude.LimitViewer: a usage source has a reading
// of the account, taken after the last limit event the pool took for it, and no
// limit hold stands. Without a usage source it is always false: the pool then
// only forgets a limit, which is not a view of it.
func (p *Pool) LimitContradicted(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clk.Now()
	p.reconcileLocked(now)
	if p.o.Poller == nil || !p.o.Poller.HasSources() || p.holdUntilLocked(name).After(now) {
		return false
	}
	base := p.o.Poller.Base(name)
	return len(base.Windows) > 0 && base.FetchedAt.After(p.limitSeen[name])
}

// Unlimit drops the limit hold of an account and the poller's limit events for
// it (the operator's answer to a limit that is not real).
func (p *Pool) Unlimit(name string) error {
	p.mu.Lock()
	if _, ok := p.cfg.Account(name); !ok {
		p.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
	}
	delete(p.holds, name)
	p.mu.Unlock()
	if p.o.Poller != nil {
		p.o.Poller.ClearLimit(name)
	}
	return nil
}
