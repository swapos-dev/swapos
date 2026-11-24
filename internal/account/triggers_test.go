package account

import (
	"strings"
	"testing"
	"time"
)

const triggerCfg = `
policy: {timezone: Europe/Copenhagen, expiry_warning: 24h}
accounts:
  - name: main
    priority: 1
    reserve: 10%
    expires_at: 2026-12-02T10:00:00Z
  - name: plain
    priority: 2
    threshold: {weekly: 80}
  - name: sched
    priority: 3
    schedule:
      - {from: "09:00", to: "18:00", mode: reserve}
  - name: excl
    priority: 4
    schedule:
      - {from: "09:00", to: "18:00", mode: exclude}
  - name: gone
    priority: 5
    expires_at: 2026-11-30
`

func TestTriggers(t *testing.T) {
	c := mustCfg(t, triggerCfg)
	opus := "claude-opus-5-5"
	tests := []struct {
		name     string
		account  string
		st       State
		req      Request
		leave    bool
		hard     bool
		trigger  Trigger
		contains string
	}{
		{"nothing fires", "plain", usage(10, 10), Request{Interactive: true}, false, false, TriggerNone, ""},
		{"soft 5h threshold", "plain", usage(90, 10), Request{}, true, false, TriggerThreshold, "5h window at 90%"},
		{"just below soft", "plain", usage(89.9, 10), Request{}, false, false, TriggerNone, ""},
		{"hard 5h", "plain", usage(98, 10), Request{}, true, true, TriggerHard, "hard threshold"},
		{"hard weekly", "plain", usage(10, 99), Request{}, true, true, TriggerHard, "weekly"},
		{"account override weekly 80", "plain", usage(10, 80), Request{}, true, false, TriggerThreshold, "weekly window at 80%"},
		{"limit hit", "plain", State{LimitedUntil: now0.Add(time.Hour)}, Request{}, true, true, TriggerLimitHit, "limited until 2026-12-01T13:00:00Z"},
		{"limit over", "plain", State{LimitedUntil: now0.Add(-time.Hour)}, Request{}, false, false, TriggerNone, ""},
		{"limit beats threshold", "plain", func() State { s := usage(91, 10); s.LimitedUntil = now0.Add(time.Hour); return s }(), Request{}, true, true, TriggerLimitHit, ""},
		{"manual drain", "plain", State{Drained: true}, Request{}, true, false, TriggerManual, "drained"},
		{"model limit soft", "plain", withModel(usage(10, 10), "opus", 85, time.Hour), Request{Model: opus}, true, false, TriggerModelLimit, "weekly:opus"},
		{"model limit via weekly fallback threshold", "plain", withModel(usage(10, 10), "opus", 80, time.Hour), Request{Model: opus}, true, false, TriggerModelLimit, ""},
		{"model limit hard", "plain", withModel(usage(10, 10), "opus", 99, time.Hour), Request{Model: opus}, true, true, TriggerModelLimit, "hard"},
		{"other family ignored", "plain", withModel(usage(10, 10), "opus", 100, time.Hour), Request{Model: "claude-sonnet-5-5"}, false, false, TriggerNone, ""},
		{"unknown model ignores model windows", "plain", withModel(usage(10, 10), "opus", 100, time.Hour), Request{Model: "mystery"}, false, false, TriggerNone, ""},
		{"expired", "gone", usage(1, 1), Request{}, true, true, TriggerExpiry, "expired"},
		{"expiry warning with long task", "main", usage(1, 1), Request{Long: true, Interactive: true}, true, false, TriggerExpiry, "no long tasks"},
		{"expiry warning, short task", "main", usage(1, 1), Request{Interactive: true}, false, false, TriggerNone, ""},
		{"reserve: non-interactive threshold lowered", "main", usage(81, 1), Request{}, true, false, TriggerThreshold, "minus 10% reserve"},
		{"reserve: interactive keeps full threshold", "main", usage(81, 1), Request{Interactive: true}, false, false, TriggerNone, ""},
		{"reserve schedule hits batch", "sched", usage(1, 1), Request{}, true, false, TriggerSchedule, "reserved for interactive"},
		{"reserve schedule spares interactive", "sched", usage(1, 1), Request{Interactive: true}, false, false, TriggerNone, ""},
		{"exclude schedule hits interactive too", "excl", usage(1, 1), Request{Interactive: true}, true, false, TriggerSchedule, "excluded by schedule until 2026-12-01T17:00:00Z"},
		{"unknown usage fires no usage trigger", "plain", State{}, Request{}, false, false, TriggerNone, ""},
		{"stale usage fires no usage trigger", "plain", func() State { s := usage(99, 99); s.Usage.FetchedAt = now0.Add(-time.Hour); return s }(), Request{}, false, false, TriggerNone, ""},
		{"reset window counts as empty", "plain", usageR(99, 10, -time.Minute, time.Hour), Request{}, false, false, TriggerNone, ""},
		{"unknown account", "ghost", State{}, Request{}, true, true, TriggerNone, "unknown account"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Triggers(c, tc.account, tc.st, tc.req, now0)
			if got.Leave != tc.leave || got.Hard != tc.hard || got.Trigger != tc.trigger {
				t.Fatalf("got %+v, want leave=%v hard=%v trigger=%q", got, tc.leave, tc.hard, tc.trigger)
			}
			if !strings.Contains(got.Reason, tc.contains) {
				t.Errorf("reason %q does not contain %q", got.Reason, tc.contains)
			}
		})
	}
}

func TestTriggersIgnoreLongTaskAfterExpiry(t *testing.T) {
	c := mustCfg(t, `accounts: [{name: a, expires_at: 2026-12-01T12:00:00Z}]`)
	got := Triggers(c, "a", State{}, Request{Long: true}, now0) // expired exactly now
	if !got.Hard || got.Trigger != TriggerExpiry {
		t.Errorf("got %+v", got)
	}
	got = Triggers(c, "a", State{}, Request{Long: true}, now0.Add(-48*time.Hour)) // outside warning
	if got.Leave {
		t.Errorf("got %+v", got)
	}
}
