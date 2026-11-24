package account

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// acctEval is one account evaluated for one request.
type acctEval struct {
	a        *Account
	st       State
	blockers []blocker
	fresh    bool // usage is known and not stale
}

func (ae *acctEval) eligible() bool { return len(ae.blockers) == 0 }

func (ae *acctEval) why() string {
	rs := make([]string, len(ae.blockers))
	for i, b := range ae.blockers {
		rs[i] = b.reason
	}
	return strings.Join(rs, "; ")
}

// eval is the whole table evaluated for one request, accounts sorted by name.
type eval struct {
	cfg   *Config
	req   Request
	now   time.Time
	accts []*acctEval
}

func (c *Config) evaluate(table map[string]State, req Request, now time.Time) *eval {
	e := &eval{cfg: c, req: req, now: now}
	as := make([]*Account, 0, len(c.byName))
	for i := range c.Accounts {
		if a := &c.Accounts[i]; c.byName[a.Name] == a {
			as = append(as, a)
		}
	}
	sort.Slice(as, func(i, j int) bool { return as[i].Name < as[j].Name })
	for _, a := range as {
		st := table[a.Name]
		ae := &acctEval{a: a, st: st, fresh: c.usageFresh(st, now)}
		if !c.Pool.Enabled && a.Name != c.defaultName {
			ae.blockers = []blocker{{kind: "pool", reason: fmt.Sprintf("pool disabled: only %q is used", c.defaultName)}}
		} else {
			ae.blockers = c.filtersFor(a, st, req, now, c.Pool.Enabled)
		}
		e.accts = append(e.accts, ae)
	}
	return e
}

// Pick chooses the account for a request: filters, then the strategy chain with
// tolerance, then priority and name; guarded by cooldown. It is a pure function
// of its inputs. The per-session lock is the daemon's job.
func Pick(cfg *Config, table map[string]State, req Request, now time.Time) Decision {
	return cfg.evaluate(table, req, now).decide()
}

func (e *eval) decide() Decision {
	c := e.cfg
	d := Decision{Rejected: map[string]string{}}
	var elig []*acctEval
	for _, ae := range e.accts {
		if ae.eligible() {
			elig = append(elig, ae)
		} else {
			d.Rejected[ae.a.Name] = ae.why()
		}
	}
	if !c.Pool.Enabled {
		d.Chain = []string{"pool-disabled"}
	}
	if len(e.accts) == 0 {
		d.Wait, d.Reason = true, "no accounts configured"
		return d
	}
	if len(elig) == 0 {
		until, who := e.waitUntil()
		d.Wait, d.Until = true, until
		if until.IsZero() {
			d.Reason = "no eligible account and no known time one becomes free"
		} else {
			d.Reason = fmt.Sprintf("no eligible account; earliest is %s at %s", who, ts(until))
		}
		return d
	}
	if !c.Pool.Enabled {
		d.Account = elig[0].a.Name
		d.Reason = fmt.Sprintf("pool disabled: using default account %s", d.Account)
		return d
	}

	// cooldown guard: keep a still-eligible current account after a recent switch
	if cur := findEval(elig, e.req.CurrentAccount); cur != nil && c.Policy.Cooldown > 0 &&
		!e.req.LastSwitchAt.IsZero() && e.now.Sub(e.req.LastSwitchAt) < c.Policy.Cooldown &&
		e.req.Reason != TriggerLimitHit && e.req.Reason != TriggerHard {
		d.Account, d.Chain = cur.a.Name, []string{"cooldown"}
		d.Reason = fmt.Sprintf("cooldown: kept %s, last switch %s", cur.a.Name, ts(e.req.LastSwitchAt))
		return d
	}

	cands := elig
	var decider, note string
	for _, s := range c.strategies {
		if len(cands) == 1 {
			break
		}
		scores := e.scoreAll(s, cands)
		cands = e.narrow(s, cands, scores)
		d.Chain = append(d.Chain, s.String())
		decider = s.String()
		if len(cands) == 1 {
			note = scores[cands[0].a.Name].note
		}
	}
	switch {
	case len(elig) == 1:
		d.Chain = append(d.Chain, "only-eligible")
		decider = "only-eligible"
	case len(cands) > 1:
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].a.prio != cands[j].a.prio {
				return cands[i].a.prio < cands[j].a.prio
			}
			return cands[i].a.Name < cands[j].a.Name
		})
		if cands[0].a.prio != cands[1].a.prio {
			decider, note = "priority", fmt.Sprintf("priority %d", cands[0].a.prio)
		} else {
			decider, note = "name", "all else equal"
		}
		d.Chain = append(d.Chain, decider)
	}
	pick := cands[0]
	d.Account = pick.a.Name
	if decider == "only-eligible" {
		d.Reason = fmt.Sprintf("%s is the only eligible account", d.Account)
	} else {
		d.Reason = fmt.Sprintf("%s chosen by %s: %s", d.Account, decider, note)
	}
	if !pick.fresh {
		d.Reason += "; usage unknown"
	}
	return d
}

func findEval(l []*acctEval, name string) *acctEval {
	for _, ae := range l {
		if ae.a.Name == name {
			return ae
		}
	}
	return nil
}

// waitUntil is the earliest time a rejected account may become eligible by a
// window reset or the end of its limit: every blocker of the account must have
// a known end, and the account is free when the last of them ends.
func (e *eval) waitUntil() (time.Time, string) {
	var best time.Time
	who := ""
	for _, ae := range e.accts {
		var free time.Time
		resolvable := len(ae.blockers) > 0
		for _, b := range ae.blockers {
			if b.until.IsZero() || !b.until.After(e.now) {
				resolvable = false
				break
			}
			if b.until.After(free) {
				free = b.until
			}
		}
		if resolvable && (best.IsZero() || free.Before(best)) {
			best, who = free, ae.a.Name
		}
	}
	return best, who
}
