package account

import (
	"fmt"
	"strings"
	"time"
)

const (
	stBest     = "best"
	stReset    = "reset-soonest"
	stExpiring = "expiring-first"
	stFill     = "fill-first"
	stNext     = "next-available"
	stRR       = "round-robin"
	stCost     = "cost-aware"
)

// Strategy is one link of the strategy chain (ADR-0005 §3).
type Strategy struct {
	kind   string
	window string // reset-soonest only: 5h, weekly or any
}

// ParseStrategy parses "best", "reset-soonest[:5h|weekly|any]",
// "expiring-first", "fill-first", "next-available", "round-robin", "cost-aware".
func ParseStrategy(s string) (Strategy, error) {
	name, arg, hasArg := strings.Cut(strings.TrimSpace(s), ":")
	switch name {
	case stReset:
		w := "any"
		if hasArg {
			w = arg
		}
		if w != Window5h && w != WindowWeekly && w != "any" {
			return Strategy{}, fmt.Errorf("strategy %q: window must be 5h, weekly or any", s)
		}
		return Strategy{stReset, w}, nil
	case stBest, stExpiring, stFill, stNext, stRR, stCost:
		if hasArg {
			return Strategy{}, fmt.Errorf("strategy %q takes no argument", name)
		}
		return Strategy{kind: name}, nil
	}
	return Strategy{}, fmt.Errorf("unknown strategy %q (want best, reset-soonest[:5h|weekly|any], expiring-first, fill-first, next-available, round-robin, cost-aware)", s)
}

// String is the canonical spelling.
func (s Strategy) String() string {
	if s.kind == stReset {
		return stReset + ":" + s.window
	}
	return s.kind
}

type unit int

const (
	unitRank unit = iota // exact comparison
	unitPct              // points: tolerance.pct
	unitTime             // seconds: tolerance.time
)

func (s Strategy) unit() unit {
	switch s.kind {
	case stBest:
		return unitPct
	case stReset, stExpiring:
		return unitTime
	}
	return unitRank
}

// score ranks one account for one strategy: lower is better. Unknown scores
// (known false) rank after every known one.
type score struct {
	v     float64
	known bool
	note  string
}

func unknown(note string) score { return score{note: note} }

func (s Strategy) score(e *eval, ae *acctEval) score {
	a, st, now := ae.a, ae.st, e.now
	switch s.kind {
	case stBest:
		var num, den float64
		for _, w := range sortedKeys(e.cfg.Policy.BestWeights) {
			wt := e.cfg.Policy.BestWeights[w]
			if wt <= 0 || (isModelWindow(w) && w != ModelWindow(e.req.Model)) {
				continue
			}
			if u, _, ok := e.cfg.used(st, w, now); ok {
				num += wt * (100 - u)
				den += wt
			}
		}
		if den == 0 {
			return unknown("usage unknown")
		}
		h := num / den
		return score{-h, true, fmt.Sprintf("weighted headroom %.1f%%", h)}

	case stReset:
		ws := []string{s.window}
		if s.window == "any" {
			ws = relevantWindows(e.req)
		}
		var soonest time.Time
		for _, w := range ws {
			_, resets, ok := e.cfg.used(st, w, now)
			if ok && resets.After(now) && (soonest.IsZero() || resets.Before(soonest)) {
				soonest = resets
			}
		}
		if soonest.IsZero() {
			return unknown("usage unknown")
		}
		return score{float64(soonest.Unix()), true, "resets " + ts(soonest)}

	case stExpiring:
		if a.expires.IsZero() {
			return unknown("no expires_at")
		}
		return score{float64(a.expires.Unix()), true, "expires " + ts(a.expires)}

	case stFill:
		if a.Name == e.req.CurrentAccount {
			return score{-1, true, "current account"}
		}
		return score{float64(a.prio), true, fmt.Sprintf("priority %d", a.prio)}

	case stNext:
		return score{float64(a.prio), true, fmt.Sprintf("priority %d", a.prio)}

	case stRR:
		if st.LastUsedAt.IsZero() {
			return score{float64(time.Time{}.Unix()), true, "never used"}
		}
		return score{float64(st.LastUsedAt.Unix()), true, "last used " + ts(st.LastUsedAt)}

	case stCost:
		if a.Kind != KindAPIKey {
			return score{0, true, "subscription"}
		}
		share := 0.0
		switch {
		case a.Budget.MonthUSD > 0:
			share = st.SpentMonthUSD / a.Budget.MonthUSD
		case a.Budget.DayUSD > 0:
			share = st.SpentDayUSD / a.Budget.DayUSD
		}
		return score{1 + share, true, fmt.Sprintf("api_key, %.0f%% of budget spent", share*100)}
	}
	return unknown("unknown strategy")
}

// scoreAll scores candidates for a strategy, keyed by account name.
func (e *eval) scoreAll(s Strategy, cands []*acctEval) map[string]score {
	m := make(map[string]score, len(cands))
	for _, ae := range cands {
		m[ae.a.Name] = s.score(e, ae)
	}
	return m
}

// narrow keeps the candidates that are best for the strategy, plus those within
// the tolerance of the best. Accounts with unknown scores rank after every
// known one; if all are unknown, all stay.
func (e *eval) narrow(s Strategy, cands []*acctEval, scores map[string]score) []*acctEval {
	var known []*acctEval
	for _, ae := range cands {
		if scores[ae.a.Name].known {
			known = append(known, ae)
		}
	}
	if len(known) == 0 {
		return cands
	}
	best := scores[known[0].a.Name].v
	for _, ae := range known {
		best = min(best, scores[ae.a.Name].v)
	}
	var tol float64
	switch s.unit() {
	case unitPct:
		tol = e.cfg.Policy.Tolerance.Pct
	case unitTime:
		tol = e.cfg.Policy.Tolerance.Time.Seconds()
	}
	var out []*acctEval
	for _, ae := range known {
		if scores[ae.a.Name].v <= best+tol {
			out = append(out, ae)
		}
	}
	return out
}
