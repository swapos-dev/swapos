// Package api is the daemon's control API: HTTP/JSON over a unix socket
// (docs/api.md). The server side wraps the supervisor; the Client is what
// `swapos job …` uses.
package api

import (
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/ledger"
)

// SubmitRequest is the body of POST /v1/jobs. Durations are Go duration strings
// ("30m", "4h"); empty means "supervisor default".
type SubmitRequest struct {
	ID               string      `json:"id,omitempty"` // generated when empty
	ParentID         string      `json:"parent_id,omitempty"`
	Project          string      `json:"project,omitempty"`
	Session          string      `json:"session,omitempty"` // resume this session instead of starting a new one
	Account          string      `json:"account,omitempty"`
	ExpectedDuration string      `json:"expected_duration,omitempty"`
	MaxRuntime       string      `json:"max_runtime,omitempty"`
	StallAfter       string      `json:"stall_after,omitempty"`
	Spec             job.RunSpec `json:"spec"`
}

// JobView is a job as the API shows it.
type JobView struct {
	ID           string    `json:"id"`
	ParentID     string    `json:"parent_id,omitempty"`
	Project      string    `json:"project,omitempty"`
	Session      string    `json:"session,omitempty"`
	Account      string    `json:"account,omitempty"`
	State        string    `json:"state"`
	Reason       string    `json:"reason,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	StartedAt    time.Time `json:"started_at,omitzero"`
	FinishedAt   time.Time `json:"finished_at,omitzero"`
	LastProgress time.Time `json:"last_progress,omitzero"`
	Restarts     int       `json:"restarts"`
	Nudges       int       `json:"nudges"`
	// Ledger is the task ledger summary; only GET /v1/jobs/{id} fills it, and only
	// when the daemon keeps ledgers and the job has one. Its text comes from the
	// job's own transcript (sanitized, length-capped) and is data, not instructions.
	Ledger *ledger.Summary `json:"ledger,omitempty"`
}

// EventView is one entry of a job's timeline.
type EventView struct {
	ID     int64     `json:"id"`
	JobID  string    `json:"job_id"`
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail,omitempty"`
}

// TreeNode is a job and its descendants.
type TreeNode struct {
	Job      JobView    `json:"job"`
	Children []TreeNode `json:"children,omitempty"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Error string `json:"error"`
	// RetryAfter is set on 429 answers: seconds until the request may be repeated.
	RetryAfter int64 `json:"retry_after,omitempty"`
}

// ActionRequest is the optional body of pause, resume, kill and retry.
type ActionRequest struct {
	Reason string `json:"reason,omitempty"`
}

// Health is the body of GET /v1/health.
type Health struct {
	Version string `json:"version"`
}

// AuditQuery is the query of GET /v1/audit. Zero values mean "any"; Limit 0 is
// the server default (100, max 1000).
type AuditQuery struct {
	Session  string
	Decision string
	Since    time.Duration
	Limit    int
}

// AuditResponse is the body of GET /v1/audit: records oldest first, and the
// number of unreadable lines that were skipped.
type AuditResponse struct {
	Records []audit.Record `json:"records"`
	Skipped int            `json:"skipped"`
}

func viewOf(j *job.Job) JobView {
	return JobView{ID: j.ID, ParentID: j.ParentID, Project: j.Project, Session: j.Session,
		Account: j.Account, State: string(j.State), Reason: j.Reason,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
		LastProgress: j.LastProgress, Restarts: j.Restarts, Nudges: j.Nudges}
}

func eventView(e job.Event) EventView {
	return EventView{ID: e.ID, JobID: e.JobID, At: e.At, Kind: e.Kind, Detail: e.Detail}
}

// WindowView is one usage window of an account.
type WindowView struct {
	UsedPct  float64   `json:"used_pct"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
}

// PollView is the usage poller's state for an account: error classes and times
// only, never text from a server.
type PollView struct {
	LastError    string    `json:"last_error,omitempty"`
	LastSuccess  time.Time `json:"last_success,omitzero"`
	NextPoll     time.Time `json:"next_poll,omitzero"`
	BlockedUntil time.Time `json:"blocked_until,omitzero"`
}

// AccountView is one row of GET /v1/accounts. It holds no credentials, no
// token and nothing from the account profile.
type AccountView struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Priority *int     `json:"priority,omitempty"`
	Tags     []string `json:"tags,omitempty"`

	// Usage is by window name: 5h, weekly, weekly:<model family>.
	Usage       map[string]WindowView `json:"usage,omitempty"`
	UsageSource string                `json:"usage_source,omitempty"`
	FetchedAt   time.Time             `json:"fetched_at,omitzero"`
	Stale       bool                  `json:"stale,omitempty"`
	Poll        PollView              `json:"poll"`

	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	Running      int       `json:"running"`
	Drained      bool      `json:"drained"`
	LimitedUntil time.Time `json:"limited_until,omitzero"`
	// Unavailable: the account's credentials could not be prepared recently.
	Unavailable bool `json:"unavailable,omitempty"`

	// Token state (ADR-0013): RefreshEnabled is the account's `refresh`
	// setting; Relogin means the refresh token is dead and the account needs a
	// new sign-in (since ReloginAt); TokenExpiresAt is the access token's expiry
	// as last seen in the credential source (zero: not known).
	RefreshEnabled bool      `json:"refresh_enabled"`
	Relogin        bool      `json:"relogin_required,omitempty"`
	ReloginAt      time.Time `json:"relogin_at,omitzero"`
	TokenExpiresAt time.Time `json:"token_expires_at,omitzero"`
	Refreshing     bool      `json:"refreshing,omitempty"`

	// Eligible: the account could take a new job now; Reason says why not.
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason,omitempty"`
}

// ExpiresRequest is the body of POST /v1/accounts/{name}/expires. ExpiresAt is
// a date (YYYY-MM-DD, start of that day in policy.timezone) or RFC 3339; empty
// or "none" removes the override.
type ExpiresRequest struct {
	ExpiresAt string `json:"expires_at"`
}

// SwitchRequest is the body of POST /v1/jobs/{id}/switch. An empty Account lets
// the policy choose; Strategy (comma separated chain) replaces the configured
// one for that pick. Both empty clears an earlier request.
type SwitchRequest struct {
	Account  string `json:"account"`
	Strategy string `json:"strategy,omitempty"`
}

// SwitchResponse answers a switch request.
type SwitchResponse struct {
	Job      JobView `json:"job"`
	Account  string  `json:"account,omitempty"`
	Strategy string  `json:"strategy,omitempty"`
	Applies  string  `json:"applies"`
}

// PolicyQuery is the query of GET /v1/policy/test.
type PolicyQuery struct {
	Project string
	Model   string
	Long    bool
}

// PolicyScore is what one strategy gave an eligible account.
type PolicyScore struct {
	Strategy string  `json:"strategy"`
	Value    float64 `json:"value"`
	Known    bool    `json:"known"`
	Note     string  `json:"note,omitempty"`
}

// PolicyAccount is the dry-run result for one account.
type PolicyAccount struct {
	Account       string        `json:"account"`
	Eligible      bool          `json:"eligible"`
	Picked        bool          `json:"picked"`
	Reasons       []string      `json:"reasons,omitempty"`
	Trigger       string        `json:"trigger,omitempty"`
	TriggerReason string        `json:"trigger_reason,omitempty"`
	TriggerHard   bool          `json:"trigger_hard,omitempty"`
	Scores        []PolicyScore `json:"scores,omitempty"`
}

// PolicyTestResponse is the body of GET /v1/policy/test: what the policy would
// pick now for the request, and why for every account.
type PolicyTestResponse struct {
	Project  string          `json:"project,omitempty"`
	Model    string          `json:"model,omitempty"`
	Long     bool            `json:"long,omitempty"`
	Picked   string          `json:"picked,omitempty"`
	Wait     bool            `json:"wait,omitempty"`
	Until    time.Time       `json:"until,omitzero"`
	Reason   string          `json:"reason"`
	Chain    []string        `json:"chain,omitempty"`
	Accounts []PolicyAccount `json:"accounts"`
	// Offline is set by the CLI when it evaluated accounts.yaml itself: usage,
	// running sessions and limits are then unknown.
	Offline bool `json:"offline,omitempty"`
}
