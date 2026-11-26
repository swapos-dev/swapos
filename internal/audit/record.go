// Package audit is the policy audit log: one JSON line per policy decision
// (docs/policies.md, "Audit"). This package holds the record, the append-only
// Writer and the reader. internal/audit/emit is the hook-side sender; it lives
// in its own package because it needs the API client, and the API needs this one.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// Decisions a record can carry. "error" means the policy hook failed and answered ask.
const (
	Allow = "allow"
	Ask   = "ask"
	Deny  = "deny"
	Error = "error"
)

// Field caps, in bytes.
const (
	MaxID      = 256
	MaxText    = 4096 // cwd, reason, rule source
	MaxSummary = 512
	MaxRules   = 64
	ellipsis   = "…"
)

// Rule is one rule that matched the call.
type Rule struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
	Source   string `json:"source,omitempty"`
}

// Record is one audited policy decision. It never holds the full tool_input,
// only its SHA-256 and a short summary.
type Record struct {
	Time        time.Time `json:"time"`
	SessionID   string    `json:"session_id"`
	AgentID     string    `json:"agent_id,omitempty"`
	ToolUseID   string    `json:"tool_use_id"`
	Tool        string    `json:"tool"`
	Cwd         string    `json:"cwd"`
	Decision    string    `json:"decision"`
	Rules       []Rule    `json:"rules"`
	Reason      string    `json:"reason"`
	InputSHA256 string    `json:"input_sha256"`
	Summary     string    `json:"summary"`
	// JobID is the job the record belongs to. The daemon (or the importer) sets
	// it; a hook never does.
	JobID string `json:"job_id,omitempty"`
	// ClientTime is the time a job sent over the job socket. For those records
	// Time is the daemon's own receive time (a job cannot backdate its records).
	ClientTime time.Time `json:"client_time,omitzero"`
	// Unverified marks a record the daemon did not receive over the API: it was
	// read from a file the job could write (ADR-0014 §6, the audit fallback).
	Unverified bool `json:"unverified,omitempty"`
}

// ValidDecision reports whether d is one of allow, ask, deny, error.
func ValidDecision(d string) bool {
	switch d {
	case Allow, Ask, Deny, Error:
		return true
	}
	return false
}

// Validate checks the decision, the time and the field lengths.
func (r *Record) Validate() error {
	if !ValidDecision(r.Decision) {
		return fmt.Errorf("decision %q is not one of allow, ask, deny, error", r.Decision)
	}
	if r.Time.IsZero() {
		return errors.New("time is required")
	}
	for _, f := range []struct {
		name string
		v    string
		max  int
	}{
		{"session_id", r.SessionID, MaxID}, {"agent_id", r.AgentID, MaxID},
		{"tool_use_id", r.ToolUseID, MaxID}, {"tool", r.Tool, MaxID},
		{"cwd", r.Cwd, MaxText}, {"reason", r.Reason, MaxText},
		{"summary", r.Summary, MaxSummary + len(ellipsis)},
	} {
		if len(f.v) > f.max {
			return fmt.Errorf("%s is longer than %d bytes", f.name, f.max)
		}
	}
	if r.InputSHA256 != "" && !isHex64(r.InputSHA256) {
		return errors.New("input_sha256 must be 64 hex characters")
	}
	if len(r.Rules) > MaxRules {
		return fmt.Errorf("more than %d rules", MaxRules)
	}
	for i, ru := range r.Rules {
		if len(ru.ID) > MaxID || len(ru.Decision) > MaxID || len(ru.Source) > MaxText {
			return fmt.Errorf("rules[%d]: field too long", i)
		}
	}
	return nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Clamp shortens every over-long field (on a UTF-8 boundary, with a trailing
// "…") and drops rules beyond MaxRules, so that Validate passes. Senders call it
// instead of losing a record to a long command line or reason.
func (r *Record) Clamp() {
	for _, p := range []struct {
		v   *string
		max int
	}{
		// the cap includes the "…" Truncate appends, except for summary, whose cap has room for it
		{&r.SessionID, MaxID - len(ellipsis)}, {&r.AgentID, MaxID - len(ellipsis)},
		{&r.ToolUseID, MaxID - len(ellipsis)}, {&r.Tool, MaxID - len(ellipsis)},
		{&r.Cwd, MaxText - len(ellipsis)}, {&r.Reason, MaxText - len(ellipsis)}, {&r.Summary, MaxSummary},
	} {
		*p.v = Truncate(*p.v, p.max)
	}
	if len(r.Rules) > MaxRules {
		r.Rules = r.Rules[:MaxRules]
	}
	for i := range r.Rules {
		r.Rules[i].ID = Truncate(r.Rules[i].ID, MaxID-len(ellipsis))
		r.Rules[i].Decision = Truncate(r.Rules[i].Decision, MaxID-len(ellipsis))
		r.Rules[i].Source = Truncate(r.Rules[i].Source, MaxText-len(ellipsis))
	}
}

// Truncate cuts s to at most max bytes on a UTF-8 boundary and appends "…" when
// it cut anything (the result can be len("…") bytes over max).
func Truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// Digest is the hex SHA-256 of the raw tool_input bytes.
func Digest(input json.RawMessage) string {
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}

// Summary returns the one most telling field of tool_input, truncated to
// MaxSummary bytes: Bash command, Read/Write/Edit file_path, WebFetch url.
// Anything else (or an undecodable input) gives "".
func Summary(tool string, input json.RawMessage) string {
	var key string
	switch tool {
	case "Bash":
		key = "command"
	case "Read", "Write", "Edit":
		key = "file_path"
	case "WebFetch":
		key = "url"
	default:
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m[key], &s) != nil {
		return ""
	}
	return Truncate(s, MaxSummary)
}
