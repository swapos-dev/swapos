package supervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/swapos-dev/swapos/internal/job"
)

// A job that is not in an active state has no running process (ADR-0006,
// addendum). Agent jobs are untrusted and can provoke state changes (they write
// their own transcript), so every way out of an active state goes through move,
// which has the runtime confirm that the process tree is gone first. The same
// holds for cancelling or pausing a job that waits: whatever an earlier daemon
// or a bug left running goes before the job is declared stopped.

// stopError is a Stop that could not confirm that nothing runs.
type stopError struct {
	id  string
	to  job.State
	err error
}

func (e *stopError) Error() string {
	return fmt.Sprintf("stop job %s before it becomes %s: %v", e.id, e.to, e.err)
}

func (e *stopError) Unwrap() error { return e.err }

// isStopError reports that err left the job in its state because of Stop.
func isStopError(err error) bool {
	var se *stopError
	return errors.As(err, &se)
}

// needsStop reports whether j's process tree must be confirmed gone before it
// moves to state to.
func needsStop(j *job.Job, to job.State) bool {
	if to.Active() || j.State.Terminal() {
		return false
	}
	return j.State.Active() || to == job.Cancelled || to == job.Paused
}

// stop has the runtime confirm that nothing of j runs, ahead of a move to state
// to. A failure is recorded in the timeline, once until the state changes: the
// timers try again on every tick.
func (s *Supervisor) stop(ctx context.Context, j *job.Job, to job.State) error {
	err := s.rt.Stop(ctx, j)
	if err == nil {
		return nil
	}
	serr := &stopError{id: j.ID, to: to, err: err}
	if ctx.Err() != nil {
		return serr // shutting down, or the caller gave up
	}
	last, ok, lerr := s.store.LastEventOf(ctx, j.ID, job.EvStopFailed, job.EvState)
	if lerr != nil || (ok && last.Kind == job.EvStopFailed) {
		return errors.Join(serr, lerr)
	}
	// Like a launch error it stays on the job's own timeline and goes no further.
	e := job.Event{JobID: j.ID, At: s.clock.Now(), Kind: job.EvStopFailed,
		Detail: fmt.Sprintf("not moved to %s: %v", to, err)}
	if aerr := s.store.AddEvents(ctx, e); aerr != nil {
		return errors.Join(serr, aerr)
	}
	return serr
}
