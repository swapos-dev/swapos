// Package job defines supervised jobs (ADR-0006): their states, the allowed
// transitions between them and a persistent store.
package job

import (
	"fmt"
	"slices"
	"strings"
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
	SuspendedLimit: {WaitingReset, Running, Cancelled, Paused},
	WaitingReset:   {Running, Failed, Cancelled, Paused},
	Stalled:        {Running, SuspendedLimit, Done, Failed, Cancelled, Paused},
	Overrun:        {Running, SuspendedLimit, Stalled, Done, Failed, Cancelled, Paused},
	Paused:         {Queued, Cancelled},
	// Failed → Queued and Cancelled → Queued exist only for an explicit retry
	// (Supervisor.Retry); no timer ever takes them. Done → Queued exists only for
	// the notifier waking an idle parent (Supervisor.Wake, ADR-0006 §5).
	Done:      {Queued},
	Failed:    {Queued},
	Cancelled: {Queued},
}

// Transitions returns a copy of the table of allowed transitions.
func Transitions() map[State][]State {
	out := make(map[State][]State, len(transitions))
	for from, to := range transitions {
		out[from] = slices.Clone(to)
	}
	return out
}

// Terminal reports whether no further transition is possible.
func (s State) Terminal() bool { return s == Done || s == Failed || s == Cancelled }

// Active reports whether the job may have a live agent process. A job in any
// other state has none (ADR-0006, addendum).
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
	NudgedAt          time.Time // zero = not nudged since the last counted restart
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
	// EvLaunchFailed: a launch (start, resume, restart, the relaunch of a nudge, a
	// context handoff) failed for a reason that may pass. The detail starts with
	// "n=<failures in a row> max=<cap>". EvLaunchOK ends such a run of failures.
	EvLaunchFailed = "launch.failed"
	EvLaunchOK     = "launch.ok"
	// EvLimit counts limit suspensions. The detail starts with
	// "n=<in a row without agent output> total=<since the job was queued>";
	// n=0 records that the agent produced output again.
	EvLimit = "limit.count"
	// EvStopFailed: the job's process tree could not be confirmed gone, so the job
	// did not leave its state. Recorded once until the state changes.
	EvStopFailed = "stop.failed"
	// EvReapRetry: a kill of the job's process tree failed and the reaper retries it
	// on later ticks, or gave up (the detail says which). At most two per failure.
	EvReapRetry = "reap.retry"

	// EvChildSelf is a child's event that its parent caused itself (it killed the
	// child). It is on the parent's timeline like EvChild, but is never delivered
	// back to the parent and never wakes it.
	EvChildSelf = "child.self"

	// Notifier (ADR-0006 §5). Details are space-separated key=value pairs that
	// start with "upto=<event id>": the parent's child events up to that id are
	// handled. A wake also has "from=<event id>" (exclusive lower bound of the
	// events in its prompt), "wake=<n>/<max>" and "shown=<id,…>" (the events the
	// prompt shows in full). A suppressed wake (an ancestor was cancelled or
	// failed) has "ancestor=<job id> state=<state>".
	EvWake           = "notify.wake"
	EvWakeCapped     = "notify.wake_capped"
	EvWakeSuppressed = "notify.wake_suppressed"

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

// TransitionSource returns the state a state event's detail moved from.
func TransitionSource(detail string) (State, bool) {
	if _, ok := TransitionTarget(detail); !ok {
		return "", false
	}
	from, _, _ := strings.Cut(detail, " → ")
	return State(from), true
}

// TransitionTarget returns the state a state event's detail ("from → to:
// reason", as Transition writes it) moved to. The detail must start with the
// transition, so nothing inside a reason can pose as one.
func TransitionTarget(detail string) (State, bool) {
	from, rest, ok := strings.Cut(detail, " → ")
	if !ok || !isStateName(from) {
		return "", false
	}
	to, _, ok := strings.Cut(rest, ": ")
	if !ok || !isStateName(to) {
		return "", false
	}
	return State(to), true
}

func isStateName(s string) bool {
	return s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz_") == ""
}
