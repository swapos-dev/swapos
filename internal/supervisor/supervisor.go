// Package supervisor runs the job timers of ADR-0006: stall detection,
// expected-duration and max-runtime checks, limit-reset wake-ups, restart after
// a daemon restart, and events pushed to the parent job.
//
// The supervisor makes decisions only. Watching a job (Probe) and acting on it
// (Runtime) are interfaces, so every rule is testable with a fake clock.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

// Observation is what a probe sees of one running job right now.
type Observation struct {
	ProcessAlive   bool
	LastProgress   time.Time // newest transcript entry, tool event, commit or file change
	LimitHit       bool      // a usage-limit message or HTTP 429 is pending
	ResetAt        time.Time // when that limit resets
	WaitingOnChild bool      // blocked on a child job
	ToolRunning    bool      // a tool call is in progress
	ToolStartedAt  time.Time
	Busy           bool // the process tree uses CPU or I/O
}

// Probe observes a job.
type Probe interface {
	Observe(ctx context.Context, j *job.Job) (Observation, error)
}

// Runtime acts on a job's agent process.
type Runtime interface {
	// Start launches a queued job or resumes a suspended one (ADR-0004 ledger).
	Start(ctx context.Context, j *job.Job) error
	// Nudge resumes the session with "report status and continue".
	Nudge(ctx context.Context, j *job.Job) error
	// Restart kills the process tree and resumes the session from the ledger.
	Restart(ctx context.Context, j *job.Job) error
	// Stop checkpoints and stops the job.
	Stop(ctx context.Context, j *job.Job) error
	// CanResume reports whether an eligible account is free now (ADR-0005).
	CanResume(ctx context.Context, j *job.Job) bool
}

// Notifier delivers job events to the parent job's session or to the user.
type Notifier interface {
	Notify(ctx context.Context, parentID string, e job.Event) error
}

// Config holds the default timers (ADR-0006 §4).
type Config struct {
	StallAfter  time.Duration
	ToolTimeout time.Duration
	MaxRuntime  time.Duration
	ResetMargin time.Duration
	ProbeEvery  time.Duration
	MaxRestarts int
	MaxRunning  int // global cap on active jobs; 0 = unlimited
}

// DefaultConfig returns the ADR-0006 defaults.
func DefaultConfig() Config {
	return Config{
		StallAfter:  10 * time.Minute,
		ToolTimeout: 30 * time.Minute,
		MaxRuntime:  4 * time.Hour,
		ResetMargin: 2 * time.Minute,
		ProbeEvery:  5 * time.Minute,
		MaxRestarts: 3,
	}
}

// Supervisor evaluates every job's timers on each Tick.
type Supervisor struct {
	cfg    Config
	store  *job.Store
	clock  clock.Clock
	probe  Probe
	rt     Runtime
	notify Notifier
}

// New returns a supervisor.
func New(cfg Config, s *job.Store, c clock.Clock, p Probe, rt Runtime, n Notifier) *Supervisor {
	return &Supervisor{cfg: cfg, store: s, clock: c, probe: p, rt: rt, notify: n}
}

// Spec describes a job to submit.
type Spec struct {
	ID               string
	ParentID         string
	Project          string
	Session          string
	Account          string
	ExpectedDuration time.Duration
	MaxRuntime       time.Duration
	StallAfter       time.Duration
}

// Submit queues a new job; the next Tick starts it.
func (s *Supervisor) Submit(ctx context.Context, sp Spec) (*job.Job, error) {
	if sp.ID == "" {
		return nil, errors.New("job id required")
	}
	if _, err := s.store.Get(ctx, sp.ID); err == nil {
		return nil, fmt.Errorf("job %s already exists", sp.ID)
	} else if !errors.Is(err, job.ErrNotFound) {
		return nil, err
	}
	now := s.clock.Now()
	j := &job.Job{ID: sp.ID, ParentID: sp.ParentID, Project: sp.Project, Session: sp.Session,
		Account: sp.Account, State: job.Queued, CreatedAt: now,
		ExpectedDuration: sp.ExpectedDuration, MaxRuntime: sp.MaxRuntime, StallAfter: sp.StallAfter}
	return j, s.store.Save(ctx, j, job.Event{JobID: j.ID, At: now, Kind: job.EvState, Detail: "submitted"})
}

// Cancel stops a job and marks it cancelled.
func (s *Supervisor) Cancel(ctx context.Context, id, reason string) error {
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.State.Active() {
		if err := s.rt.Stop(ctx, j); err != nil {
			return err
		}
	}
	return s.move(ctx, j, job.Cancelled, reason)
}

// Reconcile runs once at daemon start: every job that was active but whose
// process is gone (daemon restart, reboot) is restarted from its ledger.
func (s *Supervisor) Reconcile(ctx context.Context) error {
	jobs, err := s.store.List(ctx, job.Running, job.Stalled, job.Overrun)
	if err != nil {
		return err
	}
	var errs []error
	for _, j := range jobs {
		obs, err := s.probe.Observe(ctx, j)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if obs.ProcessAlive {
			continue
		}
		errs = append(errs, s.restart(ctx, j, "reconcile: process gone after daemon restart", job.EvReconciled))
	}
	return errors.Join(errs...)
}

// Tick evaluates all non-terminal jobs once. Call it every ~30 s.
func (s *Supervisor) Tick(ctx context.Context) error {
	jobs, err := s.store.List(ctx, job.Queued, job.Running, job.Stalled, job.Overrun, job.SuspendedLimit, job.WaitingReset)
	if err != nil {
		return err
	}
	active := 0
	for _, j := range jobs {
		if j.State.Active() {
			active++
		}
	}
	var errs []error
	for _, j := range jobs {
		switch j.State {
		case job.Queued:
			if s.cfg.MaxRunning > 0 && active >= s.cfg.MaxRunning {
				continue
			}
			if err := s.start(ctx, j, "started"); err != nil {
				errs = append(errs, err)
				continue
			}
			active++
		case job.SuspendedLimit, job.WaitingReset:
			errs = append(errs, s.tickWaiting(ctx, j))
		default:
			errs = append(errs, s.tickActive(ctx, j))
		}
	}
	return errors.Join(errs...)
}

func (s *Supervisor) tickWaiting(ctx context.Context, j *job.Job) error {
	now := s.clock.Now()
	if j.State == job.SuspendedLimit {
		return s.move(ctx, j, job.WaitingReset, "waiting for limit reset at "+j.ResetAt.Format(time.RFC3339))
	}
	if !j.ResetAt.IsZero() && !now.Before(j.ResetAt.Add(s.cfg.ResetMargin)) {
		return s.start(ctx, j, "limit reset")
	}
	if now.Sub(j.ProbedAt) >= s.cfg.ProbeEvery {
		j.ProbedAt = now
		if s.rt.CanResume(ctx, j) {
			return s.start(ctx, j, "account available before reset")
		}
		return s.store.Save(ctx, j)
	}
	return nil
}

func (s *Supervisor) tickActive(ctx context.Context, j *job.Job) error {
	now := s.clock.Now()
	obs, err := s.probe.Observe(ctx, j)
	if err != nil {
		return err
	}
	if !obs.ProcessAlive {
		return s.restart(ctx, j, "process exited unexpectedly", job.EvRestart)
	}
	if obs.LastProgress.After(j.LastProgress) {
		j.LastProgress = obs.LastProgress
	}

	if obs.LimitHit {
		j.ResetAt = obs.ResetAt
		return s.move(ctx, j, job.SuspendedLimit, "usage limit")
	}

	runtime := now.Sub(j.StartedAt)
	if maxRun := pick(j.MaxRuntime, s.cfg.MaxRuntime); maxRun > 0 && runtime >= maxRun {
		if err := s.rt.Stop(ctx, j); err != nil {
			return err
		}
		return s.move(ctx, j, job.Failed, fmt.Sprintf("max runtime %s exceeded", maxRun))
	}

	// A stalled job that made progress since the nudge is running again.
	if j.State == job.Stalled && j.LastProgress.After(j.NudgedAt) {
		if err := s.move(ctx, j, job.Running, "progress after nudge"); err != nil {
			return err
		}
	}

	if exp := j.ExpectedDuration; exp > 0 {
		if j.State == job.Running && runtime >= 2*exp {
			return s.move(ctx, j, job.Overrun, fmt.Sprintf("ran %s, expected %s", runtime.Round(time.Minute), exp))
		}
		if runtime >= exp*3/2 && !j.ExpectedNotified {
			j.ExpectedNotified = true
			e := job.Event{JobID: j.ID, At: now, Kind: job.EvExpected,
				Detail: fmt.Sprintf("ran %s, expected %s", runtime.Round(time.Minute), exp)}
			if err := s.store.Save(ctx, j, e); err != nil {
				return err
			}
			if err := s.toParent(ctx, j, e); err != nil {
				return err
			}
		}
	}

	stallAfter := pick(j.StallAfter, s.cfg.StallAfter)
	idle := now.Sub(maxTime(j.LastProgress, j.StartedAt))
	if idle < stallAfter || obs.WaitingOnChild {
		return s.store.Save(ctx, j)
	}
	if obs.ToolRunning && obs.Busy && now.Sub(obs.ToolStartedAt) < s.cfg.ToolTimeout {
		return s.store.Save(ctx, j) // a long build or test, not a hang
	}

	if j.State != job.Stalled {
		if err := s.rt.Nudge(ctx, j); err != nil {
			return err
		}
		j.Nudges++
		j.NudgedAt = now
		return s.move(ctx, j, job.Stalled, fmt.Sprintf("no progress for %s", idle.Round(time.Minute)),
			job.Event{JobID: j.ID, At: now, Kind: job.EvNudge, Detail: "asked to report status and continue"})
	}
	if now.Sub(j.NudgedAt) < stallAfter {
		return s.store.Save(ctx, j)
	}
	if j.Restarts >= s.cfg.MaxRestarts {
		if err := s.rt.Stop(ctx, j); err != nil {
			return err
		}
		return s.move(ctx, j, job.Failed, fmt.Sprintf("still stalled after %d restarts", j.Restarts))
	}
	return s.restart(ctx, j, "no progress after nudge", job.EvRestart)
}

func (s *Supervisor) start(ctx context.Context, j *job.Job, reason string) error {
	if err := s.rt.Start(ctx, j); err != nil {
		return err
	}
	now := s.clock.Now()
	j.LastProgress = now
	j.ResetAt, j.ProbedAt = time.Time{}, time.Time{}
	return s.move(ctx, j, job.Running, reason)
}

func (s *Supervisor) restart(ctx context.Context, j *job.Job, reason, kind string) error {
	if err := s.rt.Restart(ctx, j); err != nil {
		return err
	}
	now := s.clock.Now()
	j.Restarts++
	j.LastProgress = now
	e := job.Event{JobID: j.ID, At: now, Kind: kind, Detail: fmt.Sprintf("restart %d: %s", j.Restarts, reason)}
	if j.State == job.Running {
		if err := s.store.Save(ctx, j, e); err != nil {
			return err
		}
		return s.toParent(ctx, j, e)
	}
	return s.move(ctx, j, job.Running, reason, e)
}

// move transitions j, saves it with its events and tells the parent.
func (s *Supervisor) move(ctx context.Context, j *job.Job, to job.State, reason string, extra ...job.Event) error {
	ev, err := j.Transition(to, reason, s.clock.Now())
	if err != nil {
		return err
	}
	if err := s.store.Save(ctx, j, append(extra, ev)...); err != nil {
		return err
	}
	return s.toParent(ctx, j, ev)
}

// toParent records the child's event on the parent's timeline and notifies it.
func (s *Supervisor) toParent(ctx context.Context, j *job.Job, e job.Event) error {
	if j.ParentID == "" || s.notify == nil {
		return nil
	}
	pe := job.Event{JobID: j.ParentID, At: e.At, Kind: job.EvChild, Detail: j.ID + ": " + e.Detail}
	if err := s.store.AddEvents(ctx, pe); err != nil {
		return err
	}
	return s.notify.Notify(ctx, j.ParentID, e)
}

func pick(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
