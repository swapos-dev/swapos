package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// A launch that fails for a reason that may pass (start, resume, restart, the
// relaunch of a nudge, a context handoff) is tried again, but not for ever and
// not on every tick: a job can provoke such failures itself (stopping the helper
// processes of its siblings), and each attempt blocks the tick. The count of
// consecutive failures lives in the job's timeline, so it survives a daemon
// restart: the newest EvLaunchFailed holds it, and a later EvLaunchOK or a
// transition to queued (retry, wake, resume by the user) starts it over.

// launchFailures returns the number of consecutive failed launches of a job and
// the time of the last one.
func (s *Supervisor) launchFailures(ctx context.Context, id string) (n int, last time.Time, err error) {
	e, ok, err := s.store.LastLaunchEvent(ctx, id)
	if err != nil || !ok || e.Kind != job.EvLaunchFailed {
		return 0, time.Time{}, err
	}
	first, _, _ := strings.Cut(e.Detail, " ")
	if n, err = strconv.Atoi(strings.TrimPrefix(first, "n=")); err != nil {
		return 0, time.Time{}, fmt.Errorf("job %s: event %d: %w", id, e.ID, err)
	}
	return n, e.At, nil
}

// launchDelay is the wait after the n-th consecutive failure (n >= 1): it
// doubles from LaunchBackoff up to LaunchBackoffMax.
func (s *Supervisor) launchDelay(n int) time.Duration {
	d := s.cfg.LaunchBackoff
	for ; n > 1 && d < s.cfg.LaunchBackoffMax; n-- {
		d *= 2
	}
	return min(d, s.cfg.LaunchBackoffMax)
}

// backingOff reports whether the next launch of the job has to wait.
func (s *Supervisor) backingOff(ctx context.Context, id string) (bool, error) {
	n, last, err := s.launchFailures(ctx, id)
	if err != nil || n == 0 {
		return false, err
	}
	return s.clock.Now().Before(last.Add(s.launchDelay(n))), nil
}

// launchFailed handles the error of a launch. It counts one that may pass and
// fails the job at MaxLaunchFailures. Not counted: no free account (the job
// waits for one), a job held elsewhere, a shutdown, and a permanent refusal,
// which the caller handles. It returns lerr, joined with what went wrong here.
//
// It saves nothing of j unless it fails the job: a failed launch changes nothing.
func (s *Supervisor) launchFailed(ctx context.Context, j *job.Job, lerr error) error {
	if ctx.Err() != nil || errors.Is(lerr, ErrNoAccount) || errors.Is(lerr, ErrHeldElsewhere) || errors.Is(lerr, ErrPermanent) {
		return lerr
	}
	n, _, err := s.launchFailures(ctx, j.ID)
	if err != nil {
		return errors.Join(lerr, err)
	}
	n++
	e := job.Event{JobID: j.ID, At: s.clock.Now(), Kind: job.EvLaunchFailed,
		Detail: fmt.Sprintf("n=%d max=%d error: %s", n, s.cfg.MaxLaunchFailures, lerr)}
	if n < s.cfg.MaxLaunchFailures {
		return errors.Join(lerr, s.store.AddEvents(ctx, e))
	}
	// Whatever the attempts left behind goes first, also for a job that is not
	// active. A job whose agent may still run, or one that is someone else's, is
	// not declared failed: the stop is tried again after the next attempt.
	if !j.State.Active() { // move stops an active one itself
		if serr := s.stop(ctx, j, job.Failed); serr != nil {
			return errors.Join(lerr, serr, s.store.AddEvents(ctx, e))
		}
	}
	// The error stays in the launch.failed event, which is not forwarded: the
	// reason reaches the parent job and its wake prompt, and the error may name
	// accounts or the daemon's paths.
	reason := fmt.Sprintf("launch failed %d times in a row (see the timeline's %s events)", n, job.EvLaunchFailed)
	err = s.move(ctx, j, job.Failed, reason, e)
	if isStopError(err) {
		err = errors.Join(err, s.store.AddEvents(ctx, e))
	}
	return errors.Join(lerr, err)
}

// launchOK returns the event that ends a run of failed launches, if there is one.
// It is saved with what the successful launch changes.
func (s *Supervisor) launchOK(ctx context.Context, id string) ([]job.Event, error) {
	n, _, err := s.launchFailures(ctx, id)
	if err != nil || n == 0 {
		return nil, err
	}
	return []job.Event{{JobID: id, At: s.clock.Now(), Kind: job.EvLaunchOK,
		Detail: fmt.Sprintf("launched after %d failed attempts", n)}}, nil
}
