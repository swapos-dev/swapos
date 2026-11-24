package account

import (
	"sort"
	"time"
)

// Score is what one strategy gave an eligible account. Lower Value ranks
// first; for "best" it is the negated headroom. Known false means usage (or the
// needed field) was unknown: such accounts rank after every known one.
type Score struct {
	Strategy string
	Value    float64
	Known    bool
	Note     string
}

// Line is the dry-run result for one account (`swapos policy test`).
type Line struct {
	Account  string
	Eligible bool
	Picked   bool     // the account Pick would choose now
	Reasons  []string // why it is not eligible; empty when eligible
	Trigger  TriggerResult
	// Scores has one entry per strategy of the chain, for eligible accounts.
	Scores []Score
}

// Explain evaluates every account for a request without choosing anything
// beyond what Pick would: per account whether it is eligible and why not, the
// triggers that fired, and the score each strategy of the chain gave. Lines are
// ordered by priority, then name. It returns plain data, no formatting.
func Explain(cfg *Config, table map[string]State, req Request, now time.Time) []Line {
	e := cfg.evaluate(table, req, now)
	d := e.decide()

	var elig []*acctEval
	for _, ae := range e.accts {
		if ae.eligible() {
			elig = append(elig, ae)
		}
	}
	scores := make(map[string][]Score, len(elig))
	for _, s := range cfg.strategies {
		for name, sc := range e.scoreAll(s, elig) {
			scores[name] = append(scores[name], Score{Strategy: s.String(), Value: sc.v, Known: sc.known, Note: sc.note})
		}
	}

	lines := make([]Line, 0, len(e.accts))
	for _, ae := range e.accts {
		l := Line{
			Account:  ae.a.Name,
			Eligible: ae.eligible(),
			Picked:   !d.Wait && d.Account == ae.a.Name,
			Trigger:  Triggers(cfg, ae.a.Name, ae.st, req, now),
			Scores:   scores[ae.a.Name],
		}
		for _, b := range ae.blockers {
			l.Reasons = append(l.Reasons, b.reason)
		}
		lines = append(lines, l)
	}
	sort.SliceStable(lines, func(i, j int) bool {
		pi, pj := cfg.byName[lines[i].Account].prio, cfg.byName[lines[j].Account].prio
		if pi != pj {
			return pi < pj
		}
		return lines[i].Account < lines[j].Account
	})
	return lines
}
