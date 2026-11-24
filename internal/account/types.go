// Package account is the account switching policy engine of ADR-0005.
//
// Everything here is a pure function over an account table: no I/O besides
// loading accounts.yaml, no goroutines, no provider calls and no clock reads
// (the caller passes the time). The daemon owns the inputs (usage poller,
// running sessions, ledger) and the per-session lock; this package only decides.
package account

import (
	"strings"
	"time"
)

// Window names. Per-model weekly windows are "weekly:<family>".
const (
	Window5h     = "5h"
	WindowWeekly = "weekly"

	modelWindowPrefix = WindowWeekly + ":"
)

// families are the model families that have their own weekly window.
var families = []string{"opus", "sonnet", "haiku", "fable"}

// ModelFamily derives the family from a model id ("claude-opus-5-5" ->
// "opus"). An unknown model gives "".
func ModelFamily(model string) string {
	m := strings.ToLower(model)
	for _, f := range families {
		if strings.Contains(m, f) {
			return f
		}
	}
	return ""
}

// ModelWindow is the per-model weekly window a model needs ("weekly:opus"),
// or "" when the model has no known family.
func ModelWindow(model string) string {
	if f := ModelFamily(model); f != "" {
		return modelWindowPrefix + f
	}
	return ""
}

func isModelWindow(w string) bool { return strings.HasPrefix(w, modelWindowPrefix) }

func validWindow(w string) bool {
	if w == Window5h || w == WindowWeekly {
		return true
	}
	if isModelWindow(w) {
		f := strings.TrimPrefix(w, modelWindowPrefix)
		for _, x := range families {
			if x == f {
				return true
			}
		}
	}
	return false
}

// Trigger names why an account is (or must be) left. They are also the
// Request.Reason values.
type Trigger string

// Triggers of ADR-0005 §1.
const (
	TriggerNone       Trigger = ""
	TriggerThreshold  Trigger = "threshold"
	TriggerHard       Trigger = "hard_threshold"
	TriggerLimitHit   Trigger = "limit_hit"
	TriggerModelLimit Trigger = "model_limit"
	TriggerExpiry     Trigger = "expiry"
	TriggerSchedule   Trigger = "schedule"
	TriggerManual     Trigger = "manual"
)

// WindowUsage is one usage window of an account.
type WindowUsage struct {
	UsedPct  float64
	ResetsAt time.Time
}

// Usage is the last polled usage of an account.
type Usage struct {
	Windows   map[string]WindowUsage
	FetchedAt time.Time // zero = never fetched = unknown
	Source    string    // informational: "poll", "limit-message", ...
}

// State is the per-account input the daemon maintains.
type State struct {
	Usage Usage // zero value = unknown
	// Running is the number of sessions on the account now. When the request's
	// CurrentAccount is this account, one of them is the requesting session
	// itself and is not counted against the concurrency cap.
	Running    int
	LastUsedAt time.Time
	// SpentDayUSD and SpentMonthUSD are the ledger totals, used for budgets.
	SpentDayUSD   float64
	SpentMonthUSD float64
	Drained       bool // manual trigger (swapos account drain)
	// ReloginRequired: the login is dead (ADR-0013); the account takes no work
	// until its credentials change.
	ReloginRequired bool
	// Refreshing: the daemon is refreshing the token now (ADR-0013); the account
	// is left out for the few seconds that takes.
	Refreshing   bool
	LimitedUntil time.Time // set by limit_hit; zero if none

	// Hysteresis memory, per window name: when the account was switched away
	// from, the used percentage then, and the ResetsAt the window reported
	// then (so "the window reset after LeftAt" is now >= LeftResetsAt).
	LeftAt       map[string]time.Time
	LeftPct      map[string]float64
	LeftResetsAt map[string]time.Time
}

// Request asks for an account for one session.
type Request struct {
	Session        string
	Project        string // absolute project directory
	Model          string
	Long           bool // a long task (matters near expiry)
	Interactive    bool // interactive use may dip into the reserve
	CurrentAccount string
	LastSwitchAt   time.Time
	Reason         Trigger // why a pick is needed; TriggerNone for a new session
}

// Decision is the result of Pick.
type Decision struct {
	Account  string // empty when Wait
	Wait     bool
	Until    time.Time // earliest time an account may become eligible; zero if unknown
	Reason   string
	Rejected map[string]string // account -> why it was not chosen as eligible
	Chain    []string          // strategies consulted, the last one decided
}

// TriggerResult is what Triggers reports for one account.
type TriggerResult struct {
	// Leave: the account must not take new work (soft) or must be left (Hard).
	Leave bool
	// Hard: running sessions must be moved, not only new work stopped.
	Hard    bool
	Trigger Trigger
	Reason  string
}
