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

// A limit suspension ends in another launch, and the entry that causes it is
// text in a transcript the job writes. Two counters bound them, both kept in the
// job's timeline like the launch failures and both started over only when the
// job is queued again:
//
//   - in a row: every suspension adds one, and only agent output of the current
//     run sets it back to zero. The resume after the n-th is delayed, and the
//     job fails at MaxLimitStreak.
//   - in total: nothing the job writes resets it (agent output can be forged);
//     the job fails at MaxLimitSuspensions.
//
// They are separate from the count of failed launches.

const (
	// DefaultLimitHorizon is how long a limit without a usable reset time (none
	// stated, or one that cannot be read) is assumed to last, from the limit event.
	// It matches the shortest real window; a usage reading that contradicts the
	// limit releases the job earlier.
	DefaultLimitHorizon = 5 * time.Hour
	// PastResetHorizon is the assumed length of a limit whose stated reset time has
	// already passed: the server still limits, but probably not for long.
	PastResetHorizon = 15 * time.Minute
)

// limitReset is the reset time a limit suspension waits for. A limit always has
// one, so that the runtime records a claim on the account: without a stated
// reset time the limit is assumed to last DefaultLimitHorizon, and with one that
// is not in the future PastResetHorizon, both from now. The bound on a time read
// from a transcript is MaxTranscriptReset, applied by the probe.
//
// A past reset time that keeps coming back means the server limits for longer
// than it says, so its horizon doubles with every suspension in a row, up to
// DefaultLimitHorizon: otherwise the 8 suspensions in a row would use up a real
// limit of a few hours.
func limitReset(stated, now time.Time, streak int) time.Time {
	switch {
	case stated.IsZero():
		return now.Add(DefaultLimitHorizon)
	case !stated.After(now):
		d := PastResetHorizon
		for n := streak; n > 1 && d < DefaultLimitHorizon; n-- {
			d *= 2
		}
		return now.Add(min(d, DefaultLimitHorizon))
	}
	return stated
}

type limitCount struct {
	streak, total int
	at            time.Time // of the newest record
}

func (s *Supervisor) limits(ctx context.Context, id string) (limitCount, error) {
	e, ok, err := s.store.LastRunEvent(ctx, id, job.EvLimit)
	if err != nil || !ok || e.Kind != job.EvLimit {
		return limitCount{}, err
	}
	c := limitCount{at: e.At}
	f := strings.Fields(e.Detail)
	if len(f) < 2 {
		return limitCount{}, fmt.Errorf("job %s: event %d: bad limit count %q", id, e.ID, e.Detail)
	}
	var e1, e2 error
	c.streak, e1 = strconv.Atoi(strings.TrimPrefix(f[0], "n="))
	c.total, e2 = strconv.Atoi(strings.TrimPrefix(f[1], "total="))
	if err := errors.Join(e1, e2); err != nil {
		return limitCount{}, fmt.Errorf("job %s: event %d: %w", id, e.ID, err)
	}
	return c, nil
}

func (s *Supervisor) limitEvent(id string, c limitCount) job.Event {
	return job.Event{JobID: id, At: s.clock.Now(), Kind: job.EvLimit,
		Detail: fmt.Sprintf("n=%d total=%d", c.streak, c.total)}
}

// limitDelay is the least wait before the resume that follows the n-th limit
// suspension in a row: none after the first, then it doubles from LimitBackoff
// up to LimitBackoffMax.
func (s *Supervisor) limitDelay(n int) time.Duration {
	if n < 2 {
		return 0
	}
	d := s.cfg.LimitBackoff
	for ; n > 2 && d < s.cfg.LimitBackoffMax; n-- {
		d *= 2
	}
	return min(d, s.cfg.LimitBackoffMax)
}

// limitBackingOff reports whether the resume of a waiting job has to wait,
// whatever its reset time or the account pool say.
func (s *Supervisor) limitBackingOff(ctx context.Context, id string) (bool, error) {
	c, err := s.limits(ctx, id)
	if err != nil || c.streak == 0 {
		return false, err
	}
	return s.clock.Now().Before(c.at.Add(s.limitDelay(c.streak))), nil
}

// agentProgressed ends a row of limit suspensions: the current run has produced
// agent output.
func (s *Supervisor) agentProgressed(ctx context.Context, id string) error {
	c, err := s.limits(ctx, id)
	if err != nil || c.streak == 0 {
		return err
	}
	c.streak = 0
	return s.store.AddEvents(ctx, s.limitEvent(id, c))
}

// limitHit takes an active job whose agent hit a usage limit out of the active
// states: into the wait, or to failed once it has been there too often. Either
// way the agent, which may well still be running, is stopped first.
func (s *Supervisor) limitHit(ctx context.Context, j *job.Job, resetAt time.Time) error {
	c, err := s.limits(ctx, j.ID)
	if err != nil {
		return err
	}
	c.streak++
	c.total++
	j.ResetAt = limitReset(resetAt, s.clock.Now(), c.streak)
	to, reason := job.SuspendedLimit, "usage limit"
	switch {
	case c.streak >= s.cfg.MaxLimitStreak:
		to, reason = job.Failed, fmt.Sprintf("usage limit hit %d times in a row without any agent output", c.streak)
	case c.total >= s.cfg.MaxLimitSuspensions:
		to, reason = job.Failed, fmt.Sprintf("usage limit suspended the job %d times since it was queued", c.total)
	}
	return s.move(ctx, j, to, reason, s.limitEvent(j.ID, c))
}

// activeTime is what max_runtime measures: the time the job has spent in active
// states since it was last queued. Waiting for a limit reset or an account,
// being paused and being queued do not count. It is read from the state events
// of the timeline. A job that is active without an event that says since when
// counts from StartedAt.
func (s *Supervisor) activeTime(ctx context.Context, j *job.Job, now time.Time) (time.Duration, error) {
	events, err := s.store.RunStateEvents(ctx, j.ID)
	if err != nil {
		return 0, err
	}
	var total time.Duration
	var since time.Time
	for _, e := range events {
		from, fok := job.TransitionSource(e.Detail)
		to, tok := job.TransitionTarget(e.Detail)
		if !fok || !tok {
			continue
		}
		switch {
		case !from.Active() && to.Active():
			since = e.At
		case from.Active() && !to.Active() && !since.IsZero():
			total += max(e.At.Sub(since), 0)
			since = time.Time{}
		}
	}
	if j.State.Active() {
		if since.IsZero() {
			since = j.StartedAt
		}
		if !since.IsZero() {
			total += max(now.Sub(since), 0)
		}
	}
	return total, nil
}
