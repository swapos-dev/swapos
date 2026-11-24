package account

import (
	"testing"
	"time"
)

// now0 is a Tuesday, 12:00 UTC (13:00 in Europe/Copenhagen).
var now0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func mustCfg(t *testing.T, y string) *Config {
	t.Helper()
	c, err := ParseConfig([]byte(y))
	if err != nil {
		t.Fatalf("ParseConfig: %v\n%s", err, y)
	}
	return c
}

// pool enables the pool in front of a policy+accounts YAML snippet.
func pool(y string) string { return "pool: {enabled: true}\n" + y }

// usage is fresh usage at now0 with both windows resetting in the future.
func usage(h5, wk float64) State {
	return usageR(h5, wk, 3*time.Hour, 72*time.Hour)
}

func usageR(h5, wk float64, r5, rw time.Duration) State {
	return State{Usage: Usage{
		FetchedAt: now0.Add(-time.Minute),
		Source:    "poll",
		Windows: map[string]WindowUsage{
			Window5h:     {UsedPct: h5, ResetsAt: now0.Add(r5)},
			WindowWeekly: {UsedPct: wk, ResetsAt: now0.Add(rw)},
		},
	}}
}

func withModel(st State, family string, pct float64, resets time.Duration) State {
	m := map[string]WindowUsage{}
	for k, v := range st.Usage.Windows {
		m[k] = v
	}
	m["weekly:"+family] = WindowUsage{UsedPct: pct, ResetsAt: now0.Add(resets)}
	st.Usage.Windows = m
	return st
}

const threeAccounts = `
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
  - {name: c, priority: 3}
`

func pickName(t *testing.T, c *Config, tab map[string]State, req Request) Decision {
	t.Helper()
	return Pick(c, tab, req, now0)
}
