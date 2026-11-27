// Package job defines supervised jobs (ADR-0006): their states, the allowed
// transitions between them and a persistent store.
package job

import (
	"fmt"
	"time"
)

// State is the lifecycle state of a job.
type State string

// Job states. See ADR-0006 §1.
const (
	Queued         State = "queued"
	Running        State = "running"
	SuspendedLimit State = "suspended_limit"
	WaitingReset   State = "waiting_reset"
	Stalled        State = "stalled"
	Overrun        State = "overrun"
	Done           State = "done"
	Failed         State = "failed"
	Cancelled      State = "cancelled"
	// Paused is a user-requested hold: no process, never started by Tick until
	// resumed (Paused → Queued) or cancelled.
	Paused State = "paused"
)

var transitions = map[State][]State{
	Queued:         {Running, Failed, Cancelled, Paused}, // Failed: refused at start for a permanent reason
	Running:        {SuspendedLimit, Stalled, Overrun, Done, Failed, Cancelled, Paused},
	SuspendedLimit: {WaitingReset, Running, Cancelled},
	WaitingReset:   {Running, Failed, Cancelled},
	Stalled:        {Running, SuspendedLimit, Failed, Cancelled, Paused},
	Overrun:        {Running, SuspendedLimit, Stalled, Done, Failed, Cancelled, Paused},
	Paused:         {Queued, Cancelled},
	// Failed → Queued and Cancelled → Queued exist only for an explicit retry
	// (Supervisor.Retry); no timer ever takes them.
	Failed:    {Queued},
	Cancelled: {Queued},
}

// Terminal reports whether no further transition is possible.
func (s State) Terminal() bool { return s == Done || s == Failed || s == Cancelled }

// Active reports whether the job has a live agent process.
func (s State) Active() bool { return s == Running || s == Stalled || s == Overrun }

// CanTransition reports whether from → to is allowed.
func CanTransition(from, to State) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Job is one supervised unit of agent work.
type Job struct {
	ID       string
	ParentID string
	Project  string
	Session  string
	Account  string

	State  State
	Reason string

	CreatedAt    time.Time
	StartedAt    time.Time
	FinishedAt   time.Time
	LastProgress time.Time

	ExpectedDuration time.Duration // 0 = unknown
	MaxRuntime       time.Duration // 0 = supervisor default
	StallAfter       time.Duration // 0 = supervisor default

	Restarts int
	// ReconcileRestarts counts restarts done by Reconcile since the job last made
	// progress; they do not count toward Restarts or MaxRestarts.
	ReconcileRestarts int
	Nudges            int
	NudgedAt          time.Time
	ResetAt           time.Time // when the account limit resets (waiting_reset)
	ProbedAt          time.Time // last early-resume probe while waiting
	ExpectedNotified  bool      // parent already told about 1.5× expected
}

// Event is an entry in a job's timeline.
type Event struct {
	ID     int64
	JobID  string
	At     time.Time
	Kind   string
	Detail string
}

// Event kinds.
const (
	EvState      = "state"
	EvNudge      = "nudge"
	EvRestart    = "restart"
	EvExpected   = "expected_exceeded"
	EvChild      = "child"
	EvReconciled = "reconciled"
	// EvAdopted: after a daemon restart the job's agent was still running and the
	// new daemon took it over instead of restarting it.
	EvAdopted = "adopted"
	// EvLeftover: at daemon start, processes were left in the cgroup of a job that
	// is not running; the daemon killed them (or the detail says why it could not).
	EvLeftover = "leftover"

	// Context guard (ADR-0007 §1 context.* signals). Details are space-separated
	// key=value pairs: "session=<id> tokens=T window=W" for soft/hard, and
	// "old=<session> new=<session>" for a handoff (the session lineage).
	EvContextSoft    = "context.soft"
	EvContextHard    = "context.hard"
	EvContextHandoff = "context.handoff"
)

// Transition moves j to state `to` at time now and returns the event to record.
func (j *Job) Transition(to State, reason string, now time.Time) (Event, error) {
	if !CanTransition(j.State, to) {
		return Event{}, fmt.Errorf("job %s: transition %s → %s not allowed", j.ID, j.State, to)
	}
	from := j.State
	j.State, j.Reason = to, reason
	if to == Running && j.StartedAt.IsZero() {
		j.StartedAt = now
	}
	if to.Terminal() {
		j.FinishedAt = now
		j.ReconcileRestarts = 0
	} else if from.Terminal() {
		j.FinishedAt = time.Time{} // retried
	}
	return Event{JobID: j.ID, At: now, Kind: EvState, Detail: fmt.Sprintf("%s → %s: %s", from, to, reason)}, nil
}
