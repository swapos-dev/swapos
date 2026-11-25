package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// ErrInvalidState is wrapped by Pause, Resume, Retry and Cancel when the job's
// current state does not allow the operation.
var ErrInvalidState = errors.New("invalid job state for this operation")

// SubmitWithSpec queues a new job together with its run spec, atomically: either
// both are stored or neither is.
func (s *Supervisor) SubmitWithSpec(ctx context.Context, sp Spec, rs job.RunSpec) (*job.Job, error) {
	j, ev, err := s.newJob(ctx, sp)
	if err != nil {
		return nil, err
	}
	if err := s.store.SaveWithSpec(ctx, j, rs, ev); err != nil {
		return nil, err
	}
	return j, nil
}

// Pause stops an active job (its session stays resumable) and holds it in the
// paused state. Tick ignores paused jobs until Resume.
func (s *Supervisor) Pause(ctx context.Context, id, reason string) error {
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if !job.CanTransition(j.State, job.Paused) {
		return fmt.Errorf("%w: job %s is %s, cannot pause", ErrInvalidState, id, j.State)
	}
	if j.State.Active() {
		if err := s.rt.Stop(ctx, j); err != nil {
			return err
		}
	}
	return s.move(ctx, j, job.Paused, orDefault(reason, "paused by user"))
}

// Resume queues a paused job; the next Tick starts it, resuming its session.
// The paused time does not count toward the job's runtime limits.
func (s *Supervisor) Resume(ctx context.Context, id string) error {
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.State != job.Paused {
		return fmt.Errorf("%w: job %s is %s, not paused", ErrInvalidState, id, j.State)
	}
	j.StartedAt = time.Time{}
	return s.move(ctx, j, job.Queued, "resumed by user")
}

// Retry re-queues a failed or cancelled job. It keeps the session (so the agent
// resumes) and resets the restart and nudge counters and the runtime clock.
func (s *Supervisor) Retry(ctx context.Context, id string) error {
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.State != job.Failed && j.State != job.Cancelled {
		return fmt.Errorf("%w: job %s is %s, only failed or cancelled jobs can be retried", ErrInvalidState, id, j.State)
	}
	j.Restarts, j.Nudges, j.ReconcileRestarts = 0, 0, 0
	j.NudgedAt, j.ResetAt, j.ProbedAt = time.Time{}, time.Time{}, time.Time{}
	j.StartedAt, j.LastProgress = time.Time{}, time.Time{}
	j.ExpectedNotified = false
	return s.move(ctx, j, job.Queued, "retried by user")
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
