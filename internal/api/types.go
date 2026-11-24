// Package api is the daemon's control API: HTTP/JSON over a unix socket
// (docs/api.md). The server side wraps the supervisor; the Client is what
// `swapos job …` uses.
package api

import (
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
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
