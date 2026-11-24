package usage

import (
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/agent/claude"
)

// SourceLimitEvent is the Usage.Source of readings made by ApplyLimit.
const SourceLimitEvent = "limit-event"

// LimitWindows is the policy windows a transcript rateLimitType limits.
func LimitWindows(rateLimitType string) []string { return limitWindows(rateLimitType) }

// limitWindows maps a transcript rateLimitType to policy window names. An
// unknown type limits both the 5h and the weekly window (the safe side).
func limitWindows(rateLimitType string) []string {
	t := strings.ToLower(strings.TrimSpace(rateLimitType))
	switch t {
	case "five_hour":
		return []string{account.Window5h}
	case "seven_day":
		return []string{account.WindowWeekly}
	}
	if fam, ok := strings.CutPrefix(t, "seven_day_"); ok {
		if w := account.ModelWindow(fam); w != "" {
			return []string{w}
		}
	}
	return []string{account.Window5h, account.WindowWeekly}
}

// ApplyLimit returns u with the window named by the event set to 100 % until
// ev.ResetsAt (clamped to now + 8 days), FetchedAt = now and Source
// "limit-event". u is not modified. An event whose reset time is not in the
// future carries no information and returns u unchanged.
//
// Trust: the caller must pass only events parsed (claude.ParseLimitEvent) from
// the transcript of the job's own account; an event for account A taken from
// another account's transcript would wrongly limit A.
func ApplyLimit(u account.Usage, ev claude.LimitEvent, now time.Time) account.Usage {
	if !ev.ResetsAt.After(now) {
		return u
	}
	ev.ResetsAt = clampReset(ev.ResetsAt, now)
	out := account.Usage{Windows: make(map[string]account.WindowUsage, len(u.Windows)+2), FetchedAt: now, Source: SourceLimitEvent}
	for k, v := range u.Windows {
		out.Windows[k] = v
	}
	for _, w := range limitWindows(ev.RateLimitType) {
		out.Windows[w] = account.WindowUsage{UsedPct: 100, ResetsAt: ev.ResetsAt}
	}
	return out
}
