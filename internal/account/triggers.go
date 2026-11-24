package account

import (
	"fmt"
	"time"
)

// blocker is one reason an account cannot take the request. until is when it
// may clear by itself (a window reset, the end of a limit); zero if unknown or
// never.
type blocker struct {
	kind   string
	hard   bool
	reason string
	until  time.Time
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// usageFresh: usage was fetched and is not older than usage_stale_after.
func (c *Config) usageFresh(st State, now time.Time) bool {
	if st.Usage.FetchedAt.IsZero() || len(st.Usage.Windows) == 0 {
		return false
	}
	if c.Policy.UsageStaleAfter > 0 && now.Sub(st.Usage.FetchedAt) > c.Policy.UsageStaleAfter {
		return false
	}
	return true
}

// used is the used percentage of a window. ok is false when unknown (stale
// usage or window not reported). A window whose reset time has passed counts as
// 0 % used.
func (c *Config) used(st State, w string, now time.Time) (used float64, resets time.Time, ok bool) {
	if !c.usageFresh(st, now) {
		return 0, time.Time{}, false
	}
	wu, has := st.Usage.Windows[w]
	if !has {
		return 0, time.Time{}, false
	}
	if !wu.ResetsAt.IsZero() && !now.Before(wu.ResetsAt) {
		return 0, wu.ResetsAt, true
	}
	return wu.UsedPct, wu.ResetsAt, true
}

// relevantWindows are the windows a request is checked against: 5h and weekly,
// plus the per-model weekly window of the requested model.
func relevantWindows(req Request) []string {
	ws := []string{Window5h, WindowWeekly}
	if mw := ModelWindow(req.Model); mw != "" {
		ws = append(ws, mw)
	}
	return ws
}

// softLevel is the threshold at which an account stops taking new work for this
// request: the threshold minus the account's reserve for non-interactive work.
func (c *Config) softLevel(a *Account, w string, req Request) float64 {
	s := c.soft(a, w)
	if !req.Interactive {
		s = max(0, s-a.reservePct)
	}
	return s
}

// triggersFor lists the triggers that fired for an account, most severe first
// (hard ones before soft ones). With usage false the usage-based triggers
// (threshold, hard_threshold, model_limit) are skipped.
func (c *Config) triggersFor(a *Account, st State, req Request, now time.Time, usage bool) []blocker {
	var out []blocker
	if st.LimitedUntil.After(now) {
		out = append(out, blocker{string(TriggerLimitHit), true, "limit hit, limited until " + ts(st.LimitedUntil), st.LimitedUntil})
	}
	if !a.expires.IsZero() && !now.Before(a.expires) {
		out = append(out, blocker{string(TriggerExpiry), true, "expired " + ts(a.expires), time.Time{}})
	}
	ws := relevantWindows(req)
	hardFired := map[string]bool{}
	if usage {
		for _, w := range ws {
			u, resets, ok := c.used(st, w, now)
			if !ok {
				continue
			}
			if h := c.hard(a, w); u >= h {
				hardFired[w] = true
				kind := TriggerHard
				if isModelWindow(w) {
					kind = TriggerModelLimit
				}
				out = append(out, blocker{string(kind), true, fmt.Sprintf("%s window at %g%% (hard threshold %g%%)", w, u, h), resets})
			}
		}
	}
	if st.Drained {
		out = append(out, blocker{string(TriggerManual), false, "drained manually", time.Time{}})
	}
	if usage {
		for _, w := range ws {
			if hardFired[w] {
				continue
			}
			u, resets, ok := c.used(st, w, now)
			if !ok {
				continue
			}
			if s := c.softLevel(a, w, req); u >= s {
				kind := TriggerThreshold
				if isModelWindow(w) {
					kind = TriggerModelLimit
				}
				why := fmt.Sprintf("%s window at %g%% (threshold %g%%)", w, u, s)
				if !req.Interactive && a.reservePct > 0 {
					why = fmt.Sprintf("%s window at %g%% (threshold %g%% minus %g%% reserve)", w, u, c.soft(a, w), a.reservePct)
				}
				out = append(out, blocker{string(kind), false, why, resets})
			}
		}
	}
	if !a.expires.IsZero() && req.Long && a.expires.Sub(now) <= c.Policy.ExpiryWarning && now.Before(a.expires) {
		out = append(out, blocker{string(TriggerExpiry), false, "expires " + ts(a.expires) + ", no long tasks", time.Time{}})
	}
	for i := range a.Schedule {
		sc := &a.Schedule[i]
		active, end := sc.activeAt(now, c.loc)
		if !active {
			continue
		}
		if sc.Mode == ModeExclude {
			out = append(out, blocker{string(TriggerSchedule), false, "excluded by schedule until " + ts(end), end})
		} else if !req.Interactive {
			out = append(out, blocker{string(TriggerSchedule), false, "reserved for interactive use by schedule until " + ts(end), end})
		}
	}
	return out
}

// Triggers reports whether an account must be left for this request, and how
// urgently: soft (stop new work) or Hard (move running sessions too). It
// reports the most severe trigger that fired.
func Triggers(cfg *Config, name string, st State, req Request, now time.Time) TriggerResult {
	a, ok := cfg.byName[name]
	if !ok {
		return TriggerResult{Leave: true, Hard: true, Reason: "unknown account " + name}
	}
	bs := cfg.triggersFor(a, st, req, now, true)
	if len(bs) == 0 {
		return TriggerResult{}
	}
	hard := false
	for _, b := range bs {
		hard = hard || b.hard
	}
	return TriggerResult{Leave: true, Hard: hard, Trigger: Trigger(bs[0].kind), Reason: bs[0].reason}
}

// filtersFor lists everything that keeps an account from taking the request:
// project rules, paid-kind and budget, the triggers, the concurrency cap and
// hysteresis. usage false is the single-account (pool disabled) mode: the
// account is only left because of a limit, expiry, schedule, drain, budget or
// concurrency, never because of a usage percentage.
func (c *Config) filtersFor(a *Account, st State, req Request, now time.Time, usage bool) []blocker {
	var out []blocker
	if p := c.projectFor(req.Project); p != nil {
		if containsString(p.Exclude, a.Name) {
			out = append(out, blocker{kind: "project", reason: fmt.Sprintf("excluded for project %q", p.Match)})
		}
		if len(p.Pin) > 0 && !containsString(p.Pin, a.Name) {
			out = append(out, blocker{kind: "project", reason: fmt.Sprintf("project %q is pinned to %v", p.Match, p.Pin)})
		}
	}
	if a.Kind == KindAPIKey && !c.Policy.AllowPaid {
		out = append(out, blocker{kind: "paid", reason: "api_key account and allow_paid is false"})
	}
	if a.Budget.DayUSD > 0 && st.SpentDayUSD >= a.Budget.DayUSD {
		out = append(out, blocker{kind: "budget", reason: fmt.Sprintf("day budget used up (%g of %g USD)", st.SpentDayUSD, a.Budget.DayUSD)})
	}
	if a.Budget.MonthUSD > 0 && st.SpentMonthUSD >= a.Budget.MonthUSD {
		out = append(out, blocker{kind: "budget", reason: fmt.Sprintf("month budget used up (%g of %g USD)", st.SpentMonthUSD, a.Budget.MonthUSD)})
	}
	if st.ReloginRequired {
		out = append(out, blocker{kind: "relogin", reason: "login is dead: relogin required"})
	}
	if st.Refreshing {
		out = append(out, blocker{kind: "refresh", reason: "token refresh in progress"})
	}
	out = append(out, c.triggersFor(a, st, req, now, usage)...)

	capacity := c.Policy.Concurrency
	if a.Concurrency > 0 {
		capacity = a.Concurrency
	}
	running := st.Running
	if req.CurrentAccount == a.Name && running > 0 {
		running-- // the requesting session itself
	}
	if running >= capacity {
		out = append(out, blocker{kind: "concurrency", reason: fmt.Sprintf("at concurrency cap (%d of %d running)", running, capacity)})
	}
	if usage {
		out = append(out, c.hysteresisFor(a, st, req, now)...)
	}
	return out
}

// hysteresisFor: an account left on window W is eligible again only below
// threshold - hysteresis points, or after W reset (ADR-0005 §4). Without
// known usage the guard cannot be evaluated and does not block.
func (c *Config) hysteresisFor(a *Account, st State, req Request, now time.Time) []blocker {
	var out []blocker
	for _, w := range sortedKeys(st.LeftAt) {
		if st.LeftAt[w].IsZero() || !containsString(relevantWindows(req), w) {
			continue
		}
		if r := st.LeftResetsAt[w]; !r.IsZero() && !now.Before(r) {
			continue // the window reset after we left
		}
		u, resets, ok := c.used(st, w, now)
		if !ok {
			continue
		}
		s := c.softLevel(a, w, req)
		if u >= s || u < s-c.Policy.Hysteresis {
			continue // over the threshold: reported by the trigger; or low enough
		}
		until := st.LeftResetsAt[w]
		if until.IsZero() && resets.After(now) {
			until = resets
		}
		why := fmt.Sprintf("hysteresis: left on %s", w)
		if p, has := st.LeftPct[w]; has {
			why += fmt.Sprintf(" at %g%%", p)
		}
		why += fmt.Sprintf(", now %g%%; eligible again below %g%% or after reset", u, s-c.Policy.Hysteresis)
		out = append(out, blocker{kind: "hysteresis", reason: why, until: until})
	}
	return out
}
