package account

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRefreshSetting(t *testing.T) {
	c, err := ParseConfig([]byte(`accounts:
  - {name: a}
  - {name: b, refresh: false}
  - {name: c, refresh: true}
  - {name: k, kind: api_key, budget: {day_usd: 5}}
  - {name: k2, kind: api_key, refresh: false, budget: {day_usd: 5}}
`))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"a": true, "b": false, "c": true, "k": false, "k2": false} {
		a, _ := c.Account(name)
		if a.RefreshEnabled() != want {
			t.Errorf("%s: RefreshEnabled = %v, want %v", name, a.RefreshEnabled(), want)
		}
	}
	_, err = ParseConfig([]byte("accounts: [{name: k, kind: api_key, refresh: true, budget: {day_usd: 5}}]"))
	if err == nil || !strings.Contains(err.Error(), "accounts[0].refresh") {
		t.Errorf("refresh: true on api_key: %v", err)
	}
	_, err = ParseConfig([]byte("accounts: [{name: a, refresh: maybe}]"))
	if err == nil {
		t.Error("refresh: maybe accepted")
	}
}

func TestRefreshBlocksTheEngine(t *testing.T) {
	c, err := ParseConfig([]byte("pool: {enabled: true}\naccounts: [{name: a}, {name: b}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, st := range []State{{ReloginRequired: true}, {Refreshing: true}} {
		table := map[string]State{"a": st, "b": {}}
		if d := Pick(c, table, Request{Session: "s"}, now); d.Wait || d.Account != "b" {
			t.Errorf("%+v: decision = %+v, want b", st, d)
		}
		table["b"] = st
		if d := Pick(c, table, Request{Session: "s"}, now); !d.Wait {
			t.Errorf("%+v: both blocked, decision = %+v", st, d)
		}
	}
}

func TestParseTestdata(t *testing.T) {
	adr, err := LoadConfig("testdata/adr0005.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p := adr.Policy
	if adr.Pool.Enabled {
		t.Error("pool must default to disabled")
	}
	if p.Cooldown != 2*time.Minute || p.Hysteresis != 5 || p.Tolerance.Pct != 2 || p.Tolerance.Time != 5*time.Minute ||
		p.UsageStaleAfter != 15*time.Minute || p.Concurrency != 3 || p.AllowPaid || p.ExpiryWarning != 24*time.Hour {
		t.Errorf("defaults wrong: %+v", p)
	}
	if p.Threshold["5h"] != 90 || p.Threshold["weekly"] != 95 || p.HardThreshold["5h"] != 98 || p.HardThreshold["weekly"] != 99 {
		t.Errorf("thresholds: %+v %+v", p.Threshold, p.HardThreshold)
	}
	got := []string{}
	for _, s := range adr.Strategies() {
		got = append(got, s.String())
	}
	if strings.Join(got, ",") != "expiring-first,reset-soonest:weekly,best" {
		t.Errorf("strategies = %v", got)
	}
	main, _ := adr.Account("main")
	if main.ReservePct() != 10 || main.Expires() != time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC) {
		t.Errorf("main: reserve %v expires %v", main.ReservePct(), main.Expires())
	}
	// the ADR example overrides 5h to 99 over a global hard of 98: hard follows
	if adr.soft(main, "5h") != 99 || adr.hard(main, "5h") != 99 {
		t.Errorf("main 5h soft/hard = %v/%v", adr.soft(main, "5h"), adr.hard(main, "5h"))
	}
	if adr.DefaultAccount() != "main" {
		t.Errorf("default = %q", adr.DefaultAccount())
	}
	api, _ := adr.Account("api")
	if api.EffectivePriority() <= 2 || api.Kind != KindAPIKey {
		t.Errorf("api: %+v", api)
	}
	if adr.projectFor("/home/x/firmware/app") == nil || adr.projectFor("/home/x/mobile") != nil {
		t.Error("ADR project match")
	}

	full, err := LoadConfig("testdata/full.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !full.Pool.Enabled || full.Policy.Timezone != "Europe/Copenhagen" || full.Policy.Hysteresis != 10 || len(full.Strategies()) != 8 {
		t.Errorf("full: %+v", full.Policy)
	}
	if full.Policy.BestWeights["5h"] != 0.3 || len(full.Policy.BestWeights) != 2 {
		t.Errorf("best_weights = %v", full.Policy.BestWeights)
	}
	fm, _ := full.Account("main")
	if !fm.Expires().Equal(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("rfc3339 expiry = %v", fm.Expires())
	}
	spare, _ := full.Account("spare")
	if !spare.Expires().Equal(time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)) { // midnight in Copenhagen
		t.Errorf("date expiry in policy tz = %v", spare.Expires())
	}
	// account threshold 5h 95 with hard 99; weekly:opus falls back as documented
	if full.soft(fm, "5h") != 95 || full.hard(fm, "5h") != 99 || full.soft(fm, "weekly:opus") != 80 || full.soft(fm, "weekly:haiku") != 90 {
		t.Error("threshold lookup")
	}
}

func TestParseEmptyAndLoad(t *testing.T) {
	c, err := ParseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.Enabled || len(c.Accounts) != 0 || len(c.Strategies()) != 1 {
		t.Errorf("empty config: %+v", c)
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file must be an error")
	}
	p := filepath.Join(t.TempDir(), "accounts.yaml")
	if err := os.WriteFile(p, []byte("accounts: [{name: x, tokn: y}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), p) {
		t.Errorf("error should name the file: %v", err)
	}
}

func TestConfigErrors(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"unknown key", "accounts: [{name: x, bogus: 1}]", "bogus"},
		{"unknown top key", "pols: {}", "pols"},
		{"token key", "accounts: [{name: x, token: abc}]", "credential store"},
		{"nested secret key", "policy: {x: {my_secret: 1}}", "credential store"},
		{"password key", "password: x", "credential store"},
		{"credentials key", "accounts: [{name: x, credentials: x}]", "credential store"},
		{"api_key_value key", "accounts: [{name: x, api_key_value: x}]", "credential store"},
		{"bad yaml", "accounts: [", "parse"},
		{"bad strategy", "policy: {strategy: [bestest]}", "policy.strategy[0]"},
		{"bad reset window", "policy: {strategy: ['reset-soonest:2h']}", "window must be"},
		{"strategy argument", "policy: {strategy: ['best:5h']}", "takes no argument"},
		{"duplicate name", "accounts: [{name: a}, {name: a}]", "accounts[1].name: duplicate"},
		{"bad name", "accounts: [{name: Upper}]", "accounts[0].name"},
		{"empty name", "accounts: [{kind: subscription}]", "accounts[0].name"},
		{"bad kind", "accounts: [{name: a, kind: bedrock}]", "accounts[0].kind"},
		{"bad reserve", "accounts: [{name: a, reserve: lots}]", "accounts[0].reserve"},
		{"reserve range", "accounts: [{name: a, reserve: 150%}]", "accounts[0].reserve"},
		{"bad expiry", "accounts: [{name: a, expires_at: tomorrow}]", "accounts[0].expires_at"},
		{"bad timezone", "policy: {timezone: Mars/Base}", "policy.timezone"},
		{"api_key without budget", "accounts: [{name: a, kind: api_key}]", "accounts[0].budget"},
		{"negative budget", "accounts: [{name: a, budget: {day_usd: -1}}]", "accounts[0].budget"},
		{"unknown window", "policy: {threshold: {1d: 50}}", "policy.threshold.1d"},
		{"unknown model family", "policy: {threshold: {'weekly:gpt': 50}}", "policy.threshold.weekly:gpt"},
		{"threshold zero", "accounts: [{name: a, threshold: {5h: 0}}]", "accounts[0].threshold.5h"},
		{"threshold over 100", "accounts: [{name: a, hard_threshold: {5h: 101}}]", "accounts[0].hard_threshold.5h"},
		{"soft above hard", "policy: {threshold: {5h: 99}}", "policy.threshold.5h"},
		{"unknown pin", "accounts: [{name: a}]\nprojects: [{match: x, pin: [nope]}]", "projects[0].pin"},
		{"unknown exclude", "accounts: [{name: a}]\nprojects: [{match: x, exclude: [nope]}]", "projects[0].exclude"},
		{"pin and exclude", "accounts: [{name: a}]\nprojects: [{match: x, pin: [a], exclude: [a]}]", "both pinned and excluded"},
		{"project without rule", "projects: [{match: x}]", "needs pin or exclude"},
		{"project without match", "accounts: [{name: a}]\nprojects: [{pin: [a]}]", "projects[0].match"},
		{"bad glob", "accounts: [{name: a}]\nprojects: [{match: '[a', pin: [a]}]", "bad glob"},
		{"schedule mode", "accounts: [{name: a, schedule: [{from: '09:00', to: '10:00', mode: nap}]}]", "accounts[0].schedule[0]"},
		{"schedule time", "accounts: [{name: a, schedule: [{from: '9am', to: '10:00', mode: exclude}]}]", "from:"},
		{"schedule to", "accounts: [{name: a, schedule: [{from: '09:00', to: '25:00', mode: exclude}]}]", "to:"},
		{"schedule empty", "accounts: [{name: a, schedule: [{from: '09:00', to: '09:00', mode: exclude}]}]", "empty window"},
		{"schedule from 24", "accounts: [{name: a, schedule: [{from: '24:00', to: '09:00', mode: exclude}]}]", "from must be before"},
		{"schedule day", "accounts: [{name: a, schedule: [{days: [funday], from: '09:00', to: '10:00', mode: exclude}]}]", "funday"},
		{"schedule short day", "accounts: [{name: a, schedule: [{days: [m], from: '09:00', to: '10:00', mode: exclude}]}]", "not mon..sun"},
		{"unknown default", "policy: {default: nope}\naccounts: [{name: a}]", "policy.default"},
		{"negative cooldown", "policy: {cooldown: -1m}", "policy.cooldown"},
		{"zero concurrency", "policy: {concurrency: -1}", "policy.concurrency"},
		{"account concurrency", "accounts: [{name: a, concurrency: -2}]", "accounts[0].concurrency"},
		{"negative priority", "accounts: [{name: a, priority: -1}]", "accounts[0].priority"},
		{"empty tag", "accounts: [{name: a, tags: ['']}]", "tags[0]"},
		{"hysteresis", "policy: {hysteresis: 101}", "policy.hysteresis"},
		{"tolerance", "policy: {tolerance: {pct: -1, time: -1m}}", "policy.tolerance.pct"},
		{"expiry warning", "policy: {expiry_warning: -1h, usage_stale_after: -1m}", "policy.expiry_warning"},
		{"best weights none", "policy: {best_weights: {5h: 0}}", "policy.best_weights"},
		{"best weights window", "policy: {best_weights: {'1d': 1}}", "policy.best_weights.1d"},
		{"best weights negative", "policy: {best_weights: {5h: -1}}", "policy.best_weights.5h"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestUsageStaleNegative(t *testing.T) {
	_, err := ParseConfig([]byte("policy: {usage_stale_after: -1m}"))
	if err == nil || !strings.Contains(err.Error(), "usage_stale_after") {
		t.Errorf("err = %v", err)
	}
}

func TestModelFamily(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5": "opus", "claude-sonnet-5-5": "sonnet", "claude-haiku-5-5": "haiku",
		"claude-fable-5-2": "fable", "CLAUDE-OPUS-4": "opus", "gpt-5": "", "": "",
	} {
		if got := ModelFamily(in); got != want {
			t.Errorf("ModelFamily(%q) = %q, want %q", in, got, want)
		}
	}
	if ModelWindow("claude-opus-5-5") != "weekly:opus" || ModelWindow("x") != "" {
		t.Error("ModelWindow")
	}
}

func TestMatchProject(t *testing.T) {
	tests := []struct {
		pattern, dir string
		want         bool
	}{
		{"/work/fw", "/work/fw", true},
		{"/work/fw", "/work/fw/app", false},
		{"/work/fw/*", "/work/fw", true},
		{"/work/fw/*", "/work/fw/app/x", true},
		{"/work/fw/*", "/work/fwx", false},
		{"/work/*", "/work/a", true},
		{"/work/*", "/work/a/b", true}, // trailing /* = everything below
		{"/work/f?", "/work/fw", true},
		{"/work/f?/*", "/work/fw/deep", true},
		{"/work/*/app", "/work/x/app", true},
		{"/work/*/app", "/work/x/y/app", false},
		{"firmware/*", "/home/u/firmware", true},
		{"firmware/*", "/home/u/firmware/app", true},
		{"firmware/*", "/home/u/mobile", false},
		{"firmware", "/home/u/firmware", true},
		{"u/firmware", "/home/u/firmware", true},
		{"/*", "/anything/at/all", true},
		{"nothing/*", "/a/b", false},
	}
	for _, tc := range tests {
		if got := matchProject(tc.pattern, tc.dir); got != tc.want {
			t.Errorf("matchProject(%q, %q) = %v, want %v", tc.pattern, tc.dir, got, tc.want)
		}
	}
	c := mustCfg(t, `
accounts: [{name: a}, {name: b}]
projects:
  - {match: "/w/x/*", pin: [a]}
  - {match: "/w/*", pin: [b]}
`)
	if p := c.projectFor("/w/x/y"); p == nil || p.Pin[0] != "a" {
		t.Error("first match must win")
	}
	if p := c.projectFor("/w/z"); p == nil || p.Pin[0] != "b" {
		t.Error("second entry")
	}
	if c.projectFor("") != nil {
		t.Error("empty dir matches nothing")
	}
}

func TestScheduleActive(t *testing.T) {
	y := `
policy: {timezone: Europe/Copenhagen}
accounts:
  - name: a
    schedule:
      - {days: [mon, tue, wed, thu, fri], from: "09:00", to: "18:00", mode: reserve}
      - {days: [sat], from: "22:00", to: "06:00", mode: exclude}
      - {from: "23:00", to: "24:00", mode: exclude}
`
	c := mustCfg(t, y)
	a, _ := c.Account("a")
	day, night, late := &a.Schedule[0], &a.Schedule[1], &a.Schedule[2]
	at := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	tests := []struct {
		name string
		sc   *Schedule
		now  string
		want bool
		end  string
	}{
		{"weekday office hours", day, "2026-12-01T12:00:00Z", true, "2026-12-01T17:00:00Z"}, // 13:00 local
		{"weekday before", day, "2026-12-01T07:59:00Z", false, ""},                          // 08:59 local
		{"weekday start edge", day, "2026-12-01T08:00:00Z", true, "2026-12-01T17:00:00Z"},   // 09:00 local
		{"weekday end edge", day, "2026-12-01T17:00:00Z", false, ""},                        // 18:00 local
		{"weekend", day, "2026-12-05T12:00:00Z", false, ""},
		{"saturday late evening", night, "2026-12-05T21:30:00Z", true, "2026-12-06T05:00:00Z"}, // 22:30 local
		{"sunday small hours", night, "2026-12-06T02:00:00Z", true, "2026-12-06T05:00:00Z"},    // 03:00 local, started Saturday
		{"sunday morning", night, "2026-12-06T06:00:00Z", false, ""},
		{"friday small hours", night, "2026-12-05T04:00:00Z", false, ""}, // started Friday: not listed
		{"timezone matters", night, "2026-12-05T20:30:00Z", false, ""},   // 21:30 local
		{"to 24:00", late, "2026-12-01T22:30:00Z", true, "2026-12-01T23:00:00Z"},
	}
	for _, tc := range tests {
		got, end := tc.sc.activeAt(at(tc.now), c.loc)
		if got != tc.want {
			t.Errorf("%s: active = %v, want %v", tc.name, got, tc.want)
		}
		if tc.want && !end.Equal(at(tc.end)) {
			t.Errorf("%s: end = %v, want %v", tc.name, end.UTC(), tc.end)
		}
	}
}
