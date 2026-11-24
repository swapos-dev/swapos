package claude

import (
	"encoding/json"
	"time"
)

// LimitEventMaxAge is how far an entry's timestamp may be from the caller's now.
const LimitEventMaxAge = 10 * time.Minute

// LimitEvent is the structured part of a synthetic rate-limit entry in a
// transcript (ADR-0004 spike 2, ADR-0012 source 2). Only fields are read, never
// the human message text.
type LimitEvent struct {
	At            time.Time // entry timestamp (zero if the entry had none)
	ResetsAt      time.Time // when the limited window resets
	RateLimitType string    // "five_hour", "seven_day", "seven_day_opus", ... or ""
}

// limitEntry is the subset of a transcript line ParseLimitEvent decodes.
type limitEntry struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	Message     *struct {
		Model string `json:"model"`
	} `json:"message"`
	Timestamp     string          `json:"timestamp"`
	IsAPIError    bool            `json:"isApiErrorMessage"`
	Error         json.RawMessage `json:"error"`
	RateLimitType json.RawMessage `json:"rateLimitType"`
	QuotaLimits   *struct {
		ResetsAt      json.RawMessage `json:"resetsAt"`
		RateLimitType json.RawMessage `json:"rateLimitType"`
	} `json:"quotaLimits"`
}

// ParseLimitEvent decodes one transcript line. It reports ok only for an entry
// with isApiErrorMessage=true, error="rate_limit" and a positive
// quotaLimits.resetsAt (Unix seconds). rateLimitType is read from quotaLimits,
// or from the entry itself when absent there.
//
// The entry must also be a main-chain assistant entry (type "assistant", not a
// sidechain), carry the synthetic model "<synthetic>" when it names a model,
// and have a timestamp within LimitEventMaxAge of now (either direction), so a
// quoted or replayed line cannot plant a limit. The caller must pass only
// lines read from the transcript of the job's own account (SWAPOS-19).
func ParseLimitEvent(line []byte, now time.Time) (LimitEvent, bool) {
	var e limitEntry
	if err := json.Unmarshal(line, &e); err != nil {
		return LimitEvent{}, false
	}
	if e.Type != "assistant" || e.IsSidechain {
		return LimitEvent{}, false
	}
	if e.Message != nil && e.Message.Model != "" && e.Message.Model != "<synthetic>" {
		return LimitEvent{}, false
	}
	at, err := time.Parse(time.RFC3339, e.Timestamp)
	if err != nil || at.Sub(now).Abs() > LimitEventMaxAge {
		return LimitEvent{}, false
	}
	if !e.IsAPIError || rawString(e.Error) != "rate_limit" || e.QuotaLimits == nil {
		return LimitEvent{}, false
	}
	n, ok := rawNum(e.QuotaLimits.ResetsAt)
	if !ok || n <= 0 || n > 1<<40 {
		return LimitEvent{}, false
	}
	ev := LimitEvent{ResetsAt: time.Unix(int64(n), 0).UTC()}
	ev.RateLimitType = rawString(e.QuotaLimits.RateLimitType)
	if ev.RateLimitType == "" {
		ev.RateLimitType = rawString(e.RateLimitType)
	}
	ev.At = at
	return ev, true
}
