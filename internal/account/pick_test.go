package account

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

type tab = map[string]State

func TestPickFilters(t *testing.T) {
	cfg := pool(`
policy: {allow_paid: false, timezone: UTC}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
projects:
  - {match: "/w/pin/*", pin: [b]}
  - {match: "/w/ex/*", exclude: [b]}
`)
	opus := "claude-opus-5-5"
	tests := []struct {
		name     string
		cfg      string
		tab      tab
		req      Request
		want     string // chosen account
		rejected map[string]string
	}{
		{"all free: priority breaks the tie", cfg, tab{}, Request{}, "a", nil},
		{"threshold on 5h", cfg, tab{"a": usage(90, 0)}, Request{}, "b", map[string]string{"a": "5h window at 90%"}},
		{"threshold on weekly", cfg, tab{"a": usage(0, 95)}, Request{}, "b", map[string]string{"a": "weekly window at 95%"}},
		{"hard threshold reason", cfg, tab{"a": usage(99, 0)}, Request{}, "b", map[string]string{"a": "hard threshold"}},
		{"model quota", cfg, tab{"a": withModel(usage(0, 0), "opus", 96, time.Hour)}, Request{Model: opus}, "b", map[string]string{"a": "weekly:opus"}},
		{"model quota only for that model", cfg, tab{"a": withModel(usage(0, 0), "opus", 96, time.Hour)}, Request{Model: "claude-haiku-5-5"}, "a", nil},
		{"limited", cfg, tab{"a": {LimitedUntil: now0.Add(time.Minute)}}, Request{}, "b", map[string]string{"a": "limit hit"}},
		{"drained", cfg, tab{"a": {Drained: true}}, Request{}, "b", map[string]string{"a": "drained"}},
		{"concurrency cap", cfg, tab{"a": {Running: 3}}, Request{}, "b", map[string]string{"a": "concurrency cap (3 of 3"}},
		{"concurrency: own session not counted", cfg, tab{"a": {Running: 3}}, Request{CurrentAccount: "a"}, "a", nil},
		{"project pin", cfg, tab{}, Request{Project: "/w/pin/app"}, "b", map[string]string{"a": "pinned to [b]"}},
		{"project exclude", cfg, tab{}, Request{Project: "/w/ex/app"}, "a", map[string]string{"b": "excluded for project"}},
		{"unmatched project is free", cfg, tab{}, Request{Project: "/w/other"}, "a", nil},
		{"unknown usage passes filters", cfg, tab{"a": {}}, Request{}, "a", nil},
		{"state of unconfigured account ignored", cfg, tab{"zzz": {Drained: true}}, Request{}, "a", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Pick(mustCfg(t, tc.cfg), tc.tab, tc.req, now0)
			if d.Wait || d.Account != tc.want {
				t.Fatalf("decision = %+v, want %s", d, tc.want)
			}
			for acct, sub := range tc.rejected {
				if !strings.Contains(d.Rejected[acct], sub) {
					t.Errorf("rejected[%s] = %q, want it to contain %q", acct, d.Rejected[acct], sub)
				}
			}
			if len(d.Rejected) != len(tc.rejected) {
				t.Errorf("rejected = %v", d.Rejected)
			}
		})
	}
}

func TestPickPaidAndBudget(t *testing.T) {
	y := func(allow string) string {
		return pool(`
policy: {allow_paid: ` + allow + `}
accounts:
  - {name: sub, priority: 1, threshold: {5h: 50}}
  - {name: api, kind: api_key, priority: 2, budget: {day_usd: 5, month_usd: 50}}
`)
	}
	full := tab{"sub": usage(60, 0)}
	// api_key never without allow_paid, even when nothing else is left
	d := Pick(mustCfg(t, y("false")), full, Request{}, now0)
	if !d.Wait || !strings.Contains(d.Rejected["api"], "allow_paid is false") {
		t.Errorf("api_key must not be used without allow_paid: %+v", d)
	}
	// with allow_paid and under budget it is the fallback
	d = Pick(mustCfg(t, y("true")), full, Request{}, now0)
	if d.Account != "api" {
		t.Errorf("want api, got %+v", d)
	}
	// over day budget, over month budget
	for name, st := range map[string]State{
		"day":   {SpentDayUSD: 5},
		"month": {SpentMonthUSD: 50.5},
	} {
		d = Pick(mustCfg(t, y("true")), tab{"sub": usage(60, 0), "api": st}, Request{}, now0)
		if !d.Wait || !strings.Contains(d.Rejected["api"], name+" budget used up") {
			t.Errorf("%s budget: %+v", name, d)
		}
	}
	d = Pick(mustCfg(t, y("true")), tab{"sub": usage(60, 0), "api": {SpentDayUSD: 4.99, SpentMonthUSD: 49}}, Request{}, now0)
	if d.Account != "api" {
		t.Errorf("under budget: %+v", d)
	}
}

func TestPickExpiryScheduleReserve(t *testing.T) {
	c := mustCfg(t, pool(`
policy: {timezone: Europe/Copenhagen}
accounts:
  - {name: a, priority: 1, expires_at: "2026-12-01T20:00:00Z"}
  - {name: b, priority: 2, expires_at: "2026-11-01"}
  - name: c
    priority: 3
    schedule: [{from: "09:00", to: "18:00", mode: exclude}]
  - {name: d, priority: 4, reserve: 20%}
`))
	d := Pick(c, tab{}, Request{Long: true}, now0)
	if d.Account != "d" {
		t.Fatalf("a near expiry (long), b expired, c scheduled out: got %+v", d)
	}
	for acct, sub := range map[string]string{"a": "no long tasks", "b": "expired", "c": "excluded by schedule"} {
		if !strings.Contains(d.Rejected[acct], sub) {
			t.Errorf("rejected[%s] = %q", acct, d.Rejected[acct])
		}
	}
	// short task: a is fine again
	if d := Pick(c, tab{}, Request{}, now0); d.Account != "a" {
		t.Errorf("short task: %+v", d)
	}
	// reserve: d at 75 % is out for batch work (90-20=70) but fine interactively
	only := tab{"a": {Drained: true}}
	only["d"] = usage(75, 0)
	if d := Pick(c, only, Request{}, now0); !d.Wait {
		t.Errorf("batch must not use the reserve: %+v", d)
	}
	if d := Pick(c, only, Request{Interactive: true}, now0); d.Account != "d" {
		t.Errorf("interactive may use the reserve: %+v", d)
	}
}

func TestPickHysteresis(t *testing.T) {
	c := mustCfg(t, pool(`
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`))
	left := func(st State, pct float64, resets time.Time) State {
		st.LeftAt = map[string]time.Time{Window5h: now0.Add(-10 * time.Minute)}
		st.LeftPct = map[string]float64{Window5h: pct}
		if !resets.IsZero() {
			st.LeftResetsAt = map[string]time.Time{Window5h: resets}
		}
		return st
	}
	tests := []struct {
		name string
		st   State
		want string
		why  string
	}{
		{"still within 5 points of the threshold", left(usage(87, 0), 92, time.Time{}), "b", "eligible again below 85%"},
		{"below threshold-5", left(usage(84.9, 0), 92, time.Time{}), "a", ""},
		{"window reset after leaving", left(usage(87, 0), 92, now0.Add(-time.Minute)), "a", ""},
		{"reset still ahead blocks", left(usage(87, 0), 92, now0.Add(time.Hour)), "b", "left on 5h at 92%"},
		{"unknown usage cannot be judged", left(State{}, 92, time.Time{}), "a", ""},
		{"never left", usage(87, 0), "a", ""},
		{"zero LeftAt ignored", func() State { s := usage(87, 0); s.LeftAt = map[string]time.Time{Window5h: {}}; return s }(), "a", ""},
		{"other windows ignored", func() State {
			s := usage(87, 0)
			s.LeftAt = map[string]time.Time{"weekly:opus": now0.Add(-time.Minute)}
			return s
		}(), "a", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Pick(c, tab{"a": tc.st}, Request{}, now0)
			if d.Account != tc.want || !strings.Contains(d.Rejected["a"], tc.why) {
				t.Errorf("got %+v, want %s / %q", d, tc.want, tc.why)
			}
		})
	}
	// hysteresis memory also makes the wait end at the window reset
	st := left(usage(87, 0), 92, now0.Add(time.Hour))
	d := Pick(c, tab{"a": st, "b": {Drained: true}}, Request{}, now0)
	if !d.Wait || !d.Until.Equal(now0.Add(time.Hour)) {
		t.Errorf("wait = %+v", d)
	}
	// without LeftResetsAt the usage ResetsAt is used
	st = left(usage(87, 0), 92, time.Time{})
	d = Pick(c, tab{"a": st, "b": {Drained: true}}, Request{}, now0)
	if !d.Wait || !d.Until.Equal(now0.Add(3*time.Hour)) {
		t.Errorf("wait = %+v", d)
	}
}

func TestPickStrategies(t *testing.T) {
	soon, late := 1*time.Hour, 5*time.Hour
	tests := []struct {
		name  string
		pol   string // extra account fields appended per account by index via accts
		strat string
		accts string
		tab   tab
		req   Request
		want  string
		chain string
	}{
		{
			name: "best: most headroom", strat: "[best]", accts: threeAccounts,
			tab:  tab{"a": usage(50, 50), "b": usage(20, 20), "c": usage(60, 60)},
			want: "b", chain: "best",
		},
		{
			name: "best: weekly only weights", strat: "[best]\n  best_weights: {weekly: 1}", accts: threeAccounts,
			tab:  tab{"a": usage(10, 80), "b": usage(85, 10), "c": usage(50, 50)},
			want: "b", chain: "best",
		},
		{
			name: "best: 5h only weights", strat: "[best]\n  best_weights: {5h: 1}", accts: threeAccounts,
			tab:  tab{"a": usage(10, 80), "b": usage(85, 10), "c": usage(50, 50)},
			want: "a", chain: "best",
		},
		{
			name: "best: model window weight only for that model", strat: "[best]\n  best_weights: {'weekly:opus': 1}", accts: threeAccounts,
			tab: tab{"a": withModel(usage(0, 0), "opus", 80, time.Hour), "b": withModel(usage(0, 0), "opus", 10, time.Hour),
				"c": withModel(usage(0, 0), "opus", 50, time.Hour)},
			req:  Request{Model: "claude-opus-5-5"},
			want: "b", chain: "best",
		},
		{
			name: "reset-soonest:5h", strat: "[reset-soonest:5h]", accts: threeAccounts,
			tab:  tab{"a": usageR(10, 10, late, soon), "b": usageR(10, 10, soon, late), "c": usageR(10, 10, late, late)},
			want: "b", chain: "reset-soonest:5h",
		},
		{
			name: "reset-soonest:weekly", strat: "[reset-soonest:weekly]", accts: threeAccounts,
			tab:  tab{"a": usageR(10, 10, late, soon), "b": usageR(10, 10, soon, late), "c": usageR(10, 10, late, late)},
			want: "a", chain: "reset-soonest:weekly",
		},
		{
			name: "reset-soonest bare = any", strat: "[reset-soonest]", accts: threeAccounts,
			tab:  tab{"a": usageR(10, 10, late, soon+time.Hour), "b": usageR(10, 10, late, late), "c": usageR(10, 10, soon-30*time.Minute, late)},
			want: "c", chain: "reset-soonest:any",
		},
		{
			name: "reset-soonest ignores windows that already reset", strat: "[reset-soonest:5h]", accts: threeAccounts,
			tab:  tab{"a": usageR(10, 10, -time.Hour, late), "b": usageR(10, 10, soon, late), "c": usageR(10, 10, late, late)},
			want: "b", chain: "reset-soonest:5h",
		},
		{
			name: "expiring-first", strat: "[expiring-first]",
			accts: `
accounts:
  - {name: a, priority: 1, expires_at: 2026-12-20}
  - {name: b, priority: 2, expires_at: 2026-12-10}
  - {name: c, priority: 3}
`,
			want: "b", chain: "expiring-first",
		},
		{
			name: "expiring-first: accounts without expiry last", strat: "[expiring-first]",
			accts: `
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
  - {name: c, priority: 3, expires_at: 2027-06-01}
`,
			want: "c", chain: "expiring-first",
		},
		{
			name: "expiring-first with no dates falls to priority", strat: "[expiring-first]", accts: threeAccounts,
			want: "a", chain: "expiring-first,priority",
		},
		{
			name: "fill-first: priority order", strat: "[fill-first]", accts: threeAccounts,
			want: "a", chain: "fill-first",
		},
		{
			name: "fill-first keeps the current account while eligible", strat: "[fill-first]", accts: threeAccounts,
			req:  Request{CurrentAccount: "b"},
			want: "b", chain: "fill-first",
		},
		{
			name: "fill-first leaves a current account that is not eligible", strat: "[fill-first]", accts: threeAccounts,
			tab:  tab{"b": {Drained: true}},
			req:  Request{CurrentAccount: "b"},
			want: "a", chain: "fill-first",
		},
		{
			name: "next-available skips limited", strat: "[next-available]", accts: threeAccounts,
			tab:  tab{"a": {LimitedUntil: now0.Add(time.Hour)}},
			want: "b", chain: "next-available",
		},
		{
			name: "next-available does not stick to the current account", strat: "[next-available]", accts: threeAccounts,
			req:  Request{CurrentAccount: "c"},
			want: "a", chain: "next-available",
		},
		{
			name: "round-robin: least recently used", strat: "[round-robin]", accts: threeAccounts,
			tab:  tab{"a": {LastUsedAt: now0.Add(-time.Minute)}, "b": {LastUsedAt: now0.Add(-time.Hour)}, "c": {LastUsedAt: now0.Add(-2 * time.Minute)}},
			want: "b", chain: "round-robin",
		},
		{
			name: "round-robin: never used first", strat: "[round-robin]", accts: threeAccounts,
			tab:  tab{"a": {LastUsedAt: now0.Add(-time.Hour)}, "b": {LastUsedAt: now0.Add(-time.Hour)}},
			want: "c", chain: "round-robin",
		},
		{
			name: "cost-aware: subscription before api_key", strat: "[cost-aware]\n  allow_paid: true",
			accts: `
accounts:
  - {name: a, kind: api_key, priority: 1, budget: {month_usd: 10}}
  - {name: b, priority: 2}
`,
			want: "b", chain: "cost-aware",
		},
		{
			name: "cost-aware: api_key by month budget share", strat: "[cost-aware]\n  allow_paid: true",
			accts: `
accounts:
  - {name: a, kind: api_key, priority: 1, budget: {month_usd: 10}}
  - {name: b, kind: api_key, priority: 2, budget: {month_usd: 100}}
  - {name: c, kind: api_key, priority: 3, budget: {day_usd: 10}}
`,
			tab:  tab{"a": {SpentMonthUSD: 8}, "b": {SpentMonthUSD: 20}, "c": {SpentDayUSD: 3}},
			want: "b", chain: "cost-aware",
		},
		{
			name: "cost-aware: day budget share", strat: "[cost-aware]\n  allow_paid: true",
			accts: `
accounts:
  - {name: a, kind: api_key, priority: 1, budget: {day_usd: 10}}
  - {name: b, kind: api_key, priority: 2, budget: {day_usd: 10}}
`,
			tab:  tab{"a": {SpentDayUSD: 6}, "b": {SpentDayUSD: 2}},
			want: "b", chain: "cost-aware",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := mustCfg(t, pool("policy:\n  strategy: "+tc.strat+"\n"+tc.accts))
			d := Pick(c, tc.tab, tc.req, now0)
			if d.Wait || d.Account != tc.want {
				t.Fatalf("decision = %+v, want %s", d, tc.want)
			}
			if got := strings.Join(d.Chain, ","); got != tc.chain {
				t.Errorf("chain = %s, want %s", got, tc.chain)
			}
			if d.Reason == "" {
				t.Error("reason must not be empty")
			}
		})
	}
}

func TestPickChainAndTolerance(t *testing.T) {
	// best (pct tolerance 2) then reset-soonest:5h
	c := mustCfg(t, pool(`
policy: {strategy: [best, "reset-soonest:5h"]}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`))
	a := usageR(50, 50, 4*time.Hour, 72*time.Hour)
	for _, tc := range []struct {
		bUsed float64
		want  string
		chain string
	}{
		{51, "b", "best,reset-soonest:5h"}, // 1 point apart: tie, reset-soonest decides
		{52, "b", "best,reset-soonest:5h"}, // exactly the tolerance: still a tie
		{52.5, "a", "best"},                // beyond it: best decides
		{47, "b", "best"},                  // b clearly ahead
	} {
		b := usageR(tc.bUsed, tc.bUsed, 1*time.Hour, 72*time.Hour)
		d := Pick(c, tab{"a": a, "b": b}, Request{}, now0)
		if d.Account != tc.want || strings.Join(d.Chain, ",") != tc.chain {
			t.Errorf("b at %v: %+v, want %s via %s", tc.bUsed, d, tc.want, tc.chain)
		}
	}

	// expiring-first (time tolerance 5m) then best
	c = mustCfg(t, pool(`
policy: {strategy: [expiring-first, best]}
accounts:
  - {name: a, priority: 1, expires_at: "2026-12-18T00:00:00Z"}
  - {name: b, priority: 2, expires_at: "2026-12-18T00:04:00Z"}
`))
	tb := tab{"a": usage(60, 60), "b": usage(10, 10)}
	d := Pick(c, tb, Request{}, now0)
	if d.Account != "b" || strings.Join(d.Chain, ",") != "expiring-first,best" {
		t.Errorf("4 minutes apart is a tie: %+v", d)
	}
	c = mustCfg(t, pool(`
policy: {strategy: [expiring-first, best], tolerance: {time: 1m}}
accounts:
  - {name: a, priority: 1, expires_at: "2026-12-18T00:00:00Z"}
  - {name: b, priority: 2, expires_at: "2026-12-18T00:04:00Z"}
`))
	d = Pick(c, tb, Request{}, now0)
	if d.Account != "a" || strings.Join(d.Chain, ",") != "expiring-first" {
		t.Errorf("tolerance 1m: %+v", d)
	}

	// the ADR example chain end to end: expiring-first -> reset-soonest:weekly -> best
	c = mustCfg(t, pool(`
policy: {strategy: [expiring-first, "reset-soonest:weekly", best]}
accounts:
  - {name: a, priority: 1, expires_at: 2026-12-16}
  - {name: b, priority: 2, expires_at: 2026-12-16}
  - {name: c, priority: 3, expires_at: 2026-12-16}
`))
	d = Pick(c, tab{
		"a": usageR(10, 10, time.Hour, 48*time.Hour),
		"b": usageR(10, 10, time.Hour, 24*time.Hour),
		"c": usageR(10, 10, time.Hour, 24*time.Hour+10*time.Minute),
	}, Request{}, now0)
	if d.Account != "b" || strings.Join(d.Chain, ",") != "expiring-first,reset-soonest:weekly" {
		t.Errorf("chain: %+v", d)
	}
	// all tie down to the end: priority decides, then name
	d = Pick(c, tab{"a": usage(10, 10), "b": usage(10, 10), "c": usage(10, 10)}, Request{}, now0)
	if d.Account != "a" || strings.Join(d.Chain, ",") != "expiring-first,reset-soonest:weekly,best,priority" {
		t.Errorf("full tie: %+v", d)
	}
	c = mustCfg(t, pool(`
accounts:
  - {name: zed}
  - {name: abe}
`))
	d = Pick(c, tab{}, Request{}, now0)
	if d.Account != "abe" || d.Chain[len(d.Chain)-1] != "name" {
		t.Errorf("name tie-break: %+v", d)
	}
}

func TestPickUnknownUsageRanksLast(t *testing.T) {
	for _, strat := range []string{"best", "reset-soonest", "reset-soonest:5h", "reset-soonest:weekly"} {
		c := mustCfg(t, pool("policy: {strategy: ["+strat+"]}\n"+threeAccounts))
		stale := usage(0, 0)
		stale.Usage.FetchedAt = now0.Add(-time.Hour) // older than usage_stale_after
		// a: never fetched, b: stale, c: known but nearly full
		d := Pick(c, tab{"a": {}, "b": stale, "c": usage(85, 85)}, Request{}, now0)
		if d.Account != "c" {
			t.Errorf("%s: known usage must outrank unknown, got %+v", strat, d)
		}
		// only unknown accounts: still usable, and the reason says so
		d = Pick(c, tab{"b": stale}, Request{}, now0)
		if d.Wait || !strings.Contains(d.Reason, "usage unknown") {
			t.Errorf("%s: %+v", strat, d)
		}
	}
	// an account that reports only one of the weighted windows still counts as known
	c := mustCfg(t, pool("policy: {strategy: [best]}\n"+threeAccounts))
	half := usage(10, 10)
	delete(half.Usage.Windows, WindowWeekly)
	d := Pick(c, tab{"a": half, "b": usage(50, 50), "c": usage(60, 60)}, Request{}, now0)
	if d.Account != "a" || strings.Contains(d.Reason, "usage unknown") {
		t.Errorf("partial usage: %+v", d)
	}
}

func TestPickCooldown(t *testing.T) {
	c := mustCfg(t, pool("policy: {strategy: [best]}\n"+threeAccounts))
	tb := tab{"a": usage(50, 50), "b": usage(10, 10), "c": usage(60, 60)} // b is best, a is current
	recent := now0.Add(-time.Minute)
	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{"recent switch: keep current", Request{CurrentAccount: "a", LastSwitchAt: recent}, "a"},
		{"cooldown over", Request{CurrentAccount: "a", LastSwitchAt: now0.Add(-3 * time.Minute)}, "b"},
		{"exactly at the cooldown", Request{CurrentAccount: "a", LastSwitchAt: now0.Add(-2 * time.Minute)}, "b"},
		{"never switched", Request{CurrentAccount: "a"}, "b"},
		{"limit_hit ignores cooldown", Request{CurrentAccount: "a", LastSwitchAt: recent, Reason: TriggerLimitHit}, "b"},
		{"hard threshold ignores cooldown", Request{CurrentAccount: "a", LastSwitchAt: recent, Reason: TriggerHard}, "b"},
		{"other trigger still cools down", Request{CurrentAccount: "a", LastSwitchAt: recent, Reason: TriggerSchedule}, "a"},
		{"no current account", Request{LastSwitchAt: recent}, "b"},
	} {
		d := Pick(c, tb, tc.req, now0)
		if d.Account != tc.want {
			t.Errorf("%s: got %+v, want %s", tc.name, d, tc.want)
		}
		if tc.want == "a" && strings.Join(d.Chain, ",") != "cooldown" {
			t.Errorf("%s: chain %v", tc.name, d.Chain)
		}
	}
	// an ineligible current account is never kept
	tb["a"] = usage(95, 50)
	d := Pick(c, tb, Request{CurrentAccount: "a", LastSwitchAt: recent}, now0)
	if d.Account != "b" {
		t.Errorf("ineligible current kept: %+v", d)
	}
	// cooldown 0 switches it off
	c = mustCfg(t, pool("policy: {cooldown: 0s}\n"+threeAccounts))
	tb["a"] = usage(50, 50)
	if d := Pick(c, tb, Request{CurrentAccount: "a", LastSwitchAt: recent}, now0); d.Account != "b" {
		t.Errorf("cooldown 0: %+v", d)
	}
}

func TestPickPoolDisabled(t *testing.T) {
	y := `
accounts:
  - {name: low, priority: 1}
  - {name: high, priority: 2}
`
	c := mustCfg(t, y)
	d := Pick(c, tab{}, Request{}, now0)
	if d.Account != "low" || strings.Join(d.Chain, ",") != "pool-disabled" || !strings.Contains(d.Rejected["high"], "pool disabled") {
		t.Errorf("default = lowest priority: %+v", d)
	}
	// usage percentages never move work off the only account...
	d = Pick(c, tab{"low": usage(99, 99)}, Request{}, now0)
	if d.Account != "low" {
		t.Errorf("single account ignores thresholds: %+v", d)
	}
	// ...and the other account is never picked, even when the default is limited
	d = Pick(c, tab{"low": {LimitedUntil: now0.Add(30 * time.Minute)}}, Request{}, now0)
	if !d.Wait || !d.Until.Equal(now0.Add(30*time.Minute)) || d.Account != "" {
		t.Errorf("limited default must wait until its reset: %+v", d)
	}
	if !strings.Contains(d.Rejected["low"], "limit hit") || !strings.Contains(d.Rejected["high"], "pool disabled") {
		t.Errorf("rejected: %v", d.Rejected)
	}
	// explicit default
	c = mustCfg(t, "policy: {default: high}"+y)
	if d := Pick(c, tab{}, Request{}, now0); d.Account != "high" {
		t.Errorf("policy.default: %+v", d)
	}
	// ties on priority fall to name
	c = mustCfg(t, `accounts: [{name: y}, {name: x}]`)
	if d := Pick(c, tab{}, Request{}, now0); d.Account != "x" {
		t.Errorf("name tie: %+v", d)
	}
	// an api_key default still needs allow_paid
	c = mustCfg(t, `accounts: [{name: k, kind: api_key, budget: {day_usd: 1}}]`)
	if d := Pick(c, tab{}, Request{}, now0); !d.Wait || d.Until != (time.Time{}) {
		t.Errorf("api_key default without allow_paid: %+v", d)
	}
	// drained, expired and over-concurrency still apply
	c = mustCfg(t, `accounts: [{name: a, concurrency: 1}]`)
	if d := Pick(c, tab{"a": {Running: 1}}, Request{}, now0); !d.Wait {
		t.Errorf("concurrency: %+v", d)
	}
}

func TestPickWait(t *testing.T) {
	c := mustCfg(t, pool(threeAccounts))
	h := time.Hour
	// a: 5h full, resets in 1h; b: weekly full, resets in 48h; c: 5h full, resets in 2h
	tb := tab{
		"a": usageR(95, 10, 1*h, 72*h),
		"b": usageR(10, 96, 3*h, 48*h),
		"c": usageR(95, 10, 2*h, 72*h),
	}
	d := Pick(c, tb, Request{}, now0)
	if !d.Wait || d.Account != "" || !d.Until.Equal(now0.Add(h)) || !strings.Contains(d.Reason, " a ") {
		t.Fatalf("wait for the earliest reset: %+v", d)
	}
	for _, n := range []string{"a", "b", "c"} {
		if d.Rejected[n] == "" {
			t.Errorf("no reason for %s", n)
		}
	}
	// an account blocked by two windows frees up when the last one resets
	tb["a"] = usageR(95, 96, 1*h, 24*h)
	d = Pick(c, tb, Request{}, now0)
	if !d.Until.Equal(now0.Add(2 * h)) { // c now frees first
		t.Errorf("until = %v", d.Until)
	}
	// limited accounts: wait until LimitedUntil
	tb = tab{"a": {LimitedUntil: now0.Add(90 * time.Minute)}, "b": {LimitedUntil: now0.Add(20 * time.Minute)}, "c": {LimitedUntil: now0.Add(40 * time.Minute)}}
	d = Pick(c, tb, Request{}, now0)
	if !d.Until.Equal(now0.Add(20 * time.Minute)) {
		t.Errorf("limited: %+v", d)
	}
	// nothing that time can fix (drained, no reset known)
	tb = tab{"a": {Drained: true}, "b": {Drained: true}, "c": {Drained: true}}
	d = Pick(c, tb, Request{}, now0)
	if !d.Wait || !d.Until.IsZero() || !strings.Contains(d.Reason, "no known time") {
		t.Errorf("unknown wait: %+v", d)
	}
	// a drained account does not become "eligible by reset" just because of a limit
	tb = tab{"a": {Drained: true, LimitedUntil: now0.Add(time.Hour)}, "b": {Drained: true}, "c": {Drained: true}}
	if d = Pick(c, tb, Request{}, now0); !d.Until.IsZero() {
		t.Errorf("drained+limited: %+v", d)
	}
	// no accounts at all
	d = Pick(mustCfg(t, "pool: {enabled: true}"), nil, Request{}, now0)
	if !d.Wait || !strings.Contains(d.Reason, "no accounts") {
		t.Errorf("no accounts: %+v", d)
	}
}

func TestPickIsDeterministic(t *testing.T) {
	c := mustCfg(t, pool(`
policy: {strategy: [round-robin, best]}
accounts:
  - {name: d}
  - {name: c}
  - {name: b}
  - {name: a}
`))
	tb := tab{
		"a": withModel(usage(40, 40), "opus", 10, time.Hour), "b": usage(40, 40), "c": usage(40, 40), "d": usage(40, 40),
	}
	req := Request{Model: "claude-opus-5-5", Project: "/x"}
	want := Pick(c, tb, req, now0)
	if want.Account != "a" {
		t.Fatalf("lowest name should win a full tie: %+v", want)
	}
	for i := 0; i < 50; i++ {
		if got := Pick(c, tb, req, now0); !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d differs:\n%+v\n%+v", i, got, want)
		}
	}
}

func TestExplain(t *testing.T) {
	c := mustCfg(t, pool(`
policy: {strategy: [best, round-robin]}
accounts:
  - {name: z, priority: 1}
  - {name: y, priority: 2}
  - {name: x, priority: 3}
`))
	tb := tab{"z": usage(95, 10), "y": usage(20, 20), "x": {}}
	lines := Explain(c, tb, Request{}, now0)
	if len(lines) != 3 || lines[0].Account != "z" || lines[1].Account != "y" || lines[2].Account != "x" {
		t.Fatalf("order (priority, name): %+v", lines)
	}
	z, y, x := lines[0], lines[1], lines[2]
	if z.Eligible || z.Picked || len(z.Reasons) == 0 || !z.Trigger.Leave || z.Trigger.Trigger != TriggerThreshold || z.Scores != nil {
		t.Errorf("z: %+v", z)
	}
	if !y.Eligible || !y.Picked || len(y.Reasons) != 0 || y.Trigger.Leave || len(y.Scores) != 2 {
		t.Errorf("y: %+v", y)
	}
	if y.Scores[0].Strategy != "best" || !y.Scores[0].Known || y.Scores[0].Value != -80 || y.Scores[1].Strategy != "round-robin" {
		t.Errorf("y scores: %+v", y.Scores)
	}
	if !x.Eligible || x.Picked || x.Scores[0].Known || x.Scores[0].Note != "usage unknown" {
		t.Errorf("x: %+v", x)
	}
	// nothing eligible: nobody is picked
	for _, l := range Explain(c, tab{"z": {Drained: true}, "y": {Drained: true}, "x": {Drained: true}}, Request{}, now0) {
		if l.Picked || l.Eligible {
			t.Errorf("%+v", l)
		}
	}
}

func TestStrategyParse(t *testing.T) {
	for in, want := range map[string]string{
		"best": "best", " best ": "best", "reset-soonest": "reset-soonest:any", "reset-soonest:any": "reset-soonest:any",
		"reset-soonest:5h": "reset-soonest:5h", "expiring-first": "expiring-first", "fill-first": "fill-first",
		"next-available": "next-available", "round-robin": "round-robin", "cost-aware": "cost-aware",
	} {
		s, err := ParseStrategy(in)
		if err != nil || s.String() != want {
			t.Errorf("ParseStrategy(%q) = %v, %v", in, s, err)
		}
	}
	for _, in := range []string{"", "bests", "reset-soonest:monthly", "best:5h", "cost-aware:x"} {
		if _, err := ParseStrategy(in); err == nil {
			t.Errorf("ParseStrategy(%q) should fail", in)
		}
	}
	if (Strategy{kind: "bogus"}).unit() != unitRank {
		t.Error("unit of unknown")
	}
	if sc := (Strategy{kind: "bogus"}).score(&eval{}, &acctEval{a: &Account{}}); sc.known {
		t.Error("unknown strategy must score unknown")
	}
}
