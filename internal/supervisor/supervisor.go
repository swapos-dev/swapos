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
	"strings"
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
	// ContextTokens and ContextWindow give the session's context size from the
	// latest main-chain turn. ContextWindow == 0 means unknown (no check).
	ContextTokens, ContextWindow int64
	// HandoffReady reports that the agent has written its handoff file for the
	// current session (the context guard asked it to at the soft threshold).
	HandoffReady bool
	// ExitedOK reports that the agent process ended with exit status 0 and left
	// nothing running: the agent finished its work, so the job is done instead of
	// being restarted. Only meaningful when ProcessAlive is false.
	ExitedOK bool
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
	// Handoff kills the process tree and starts a NEW session whose first prompt
	// is a brief built from the old one. On success j.Session is the new id.
	Handoff(ctx context.Context, j *job.Job) error
	// Stop checkpoints and stops the job.
	Stop(ctx context.Context, j *job.Job) error
	// CanResume reports whether an eligible account is free now (ADR-0005).
	CanResume(ctx context.Context, j *job.Job) bool
}

// Adopter is an optional Runtime capability: take over an agent that outlived the
// previous daemon instead of restarting it.
type Adopter interface {
	// Adopt reports whether j's still-running agent is now tracked by the runtime.
	// On false, unless the error wraps ErrTracked, Reconcile restarts the job
	// without asking whether it is alive: Restart (or Stop) must kill whatever is
	// left of it.
	Adopt(ctx context.Context, j *job.Job) (adopted bool, err error)
}

// ErrTracked is wrapped by an Adopt error for a job whose process the runtime
// already tracks: it is observed as usual.
var ErrTracked = errors.New("job process already tracked")

// ErrHeldElsewhere is wrapped by a Runtime error for a job whose session is held
// by someone else (a second daemon): the job is left alone.
var ErrHeldElsewhere = errors.New("job session held by another process")

// LeftoverKiller is an optional Runtime capability: kill what an earlier daemon
// left of a job that is not running.
type LeftoverKiller interface {
	// KillLeftover reports whether it killed processes of j. It must kill nothing
	// once ctx has ended.
	KillLeftover(ctx context.Context, j *job.Job) (killed bool, err error)
}

// ReleaseHolder is an optional Runtime capability: postpone releasing what jobs
// hold (account run copies) until every job of a Reconcile pass has been adopted
// or restarted.
type ReleaseHolder interface {
	HoldReleases() (resume func())
}

// Notifier is told about job events: parentID is the parent of e.JobID, or ""
// for a job without one (the event is then for the user).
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
	// MaxReconcileRestarts caps restarts by Reconcile without progress in between;
	// 0 = default.
	MaxReconcileRestarts int
	MaxRunning           int // global cap on active jobs; 0 = unlimited

	// Context guard (ARCHITECTURE §6.4). Fractions of the model window; zero
	// values get the defaults in New.
	ContextSoft  float64
	ContextHard  float64
	HandoffGrace time.Duration // how long after the hard threshold the agent gets to write its handoff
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

		MaxReconcileRestarts: 5,

		ContextSoft:  0.70,
		ContextHard:  0.90,
		HandoffGrace: 10 * time.Minute,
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
	d := DefaultConfig()
	if cfg.MaxReconcileRestarts <= 0 {
		cfg.MaxReconcileRestarts = d.MaxReconcileRestarts
	}
	if cfg.ContextSoft <= 0 {
		cfg.ContextSoft = d.ContextSoft
	}
	if cfg.ContextHard <= 0 {
		cfg.ContextHard = d.ContextHard
	}
	if cfg.HandoffGrace <= 0 {
		cfg.HandoffGrace = d.HandoffGrace
	}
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
	j, ev, err := s.newJob(ctx, sp)
	if err != nil {
		return nil, err
	}
	return j, s.store.Save(ctx, j, ev)
}

// ErrPermanent is wrapped by a Runtime.Start error that retrying cannot fix (for
// example a job user that may only run inside a cgroup that is not available):
// the supervisor fails the job with the reason instead of retrying every tick.
var ErrPermanent = errors.New("permanent start failure")

// ErrExists is returned when submitting an id that is already taken.
var ErrExists = errors.New("job already exists")

func (s *Supervisor) newJob(ctx context.Context, sp Spec) (*job.Job, job.Event, error) {
	if sp.ID == "" {
		return nil, job.Event{}, errors.New("job id required")
	}
	if _, err := s.store.Get(ctx, sp.ID); err == nil {
		return nil, job.Event{}, fmt.Errorf("%w: %s", ErrExists, sp.ID)
	} else if !errors.Is(err, job.ErrNotFound) {
		return nil, job.Event{}, err
	}
	now := s.clock.Now()
	j := &job.Job{ID: sp.ID, ParentID: sp.ParentID, Project: sp.Project, Session: sp.Session,
		Account: sp.Account, State: job.Queued, CreatedAt: now,
		ExpectedDuration: sp.ExpectedDuration, MaxRuntime: sp.MaxRuntime, StallAfter: sp.StallAfter}
	return j, job.Event{JobID: j.ID, At: now, Kind: job.EvState, Detail: "submitted"}, nil
}

// Cancel stops a job and marks it cancelled. A job that is already finished
// cannot be cancelled (ErrInvalidState).
func (s *Supervisor) Cancel(ctx context.Context, id, reason string) error {
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if !job.CanTransition(j.State, job.Cancelled) || j.State.Terminal() {
		return fmt.Errorf("%w: job %s is %s, cannot cancel", ErrInvalidState, id, j.State)
	}
	by := actor(ctx)
	if by != "" {
		// Recorded before the stop: a Tick that sees the process gone while Stop
		// is still running must know who caused it.
		if err := s.store.SetStopActor(ctx, id, by); err != nil {
			return err
		}
		// A caller that hangs up must not leave the kill half done.
		ctx = context.WithoutCancel(ctx)
	}
	if j.State.Active() {
		if err := s.rt.Stop(ctx, j); err != nil {
			if by != "" { // the job was not cancelled: its end is news again
				err = errors.Join(err, s.store.ClearStopActor(ctx, id))
			}
			return err
		}
	}
	return s.move(ctx, j, job.Cancelled, reason)
}

// Reconcile runs once at daemon start. First it kills what an earlier daemon left
// of jobs that are not running. Then every job that was active is adopted if its
// agent still runs; the rest are restarted from their ledger.
//
// When ctx ends (daemon shutdown) it returns without killing, restarting or
// stopping anything further, and without running the releases it holds: running
// jobs survive a shutdown, and so must the account run copies they use.
func (s *Supervisor) Reconcile(ctx context.Context) error {
	// A failed clear only leaves stale kill actors (cosmetic); it must not stop
	// adoption and the leftover kill below.
	clearErr := s.store.ClearUnfinishedStopActors(ctx)
	idle, err := s.store.List(ctx, job.Queued, job.SuspendedLimit, job.WaitingReset, job.Paused,
		job.Done, job.Failed, job.Cancelled)
	if err != nil {
		return err
	}
	jobs, err := s.store.List(ctx, job.Running, job.Stalled, job.Overrun)
	if err != nil {
		return err
	}
	resume := func() {}
	if h, ok := s.rt.(ReleaseHolder); ok {
		resume = h.HoldReleases()
	}
	var errs []error
	if clearErr != nil {
		errs = append(errs, fmt.Errorf("clear stop actors: %w", clearErr))
	}
	interrupted := func() error {
		return errors.Join(append(errs, fmt.Errorf("reconcile interrupted: %w", ctx.Err()))...)
	}

	if k, ok := s.rt.(LeftoverKiller); ok {
		for _, j := range idle {
			if ctx.Err() != nil {
				return interrupted()
			}
			killed, err := k.KillLeftover(ctx, j)
			if ctx.Err() != nil {
				return interrupted()
			}
			errs = append(errs, s.leftover(ctx, j, killed, err))
		}
	}

	// Adopt every job before any restart: a restart picks an account, and by then
	// each live agent's run copy must be held.
	type refused struct {
		j    *job.Job
		aerr error
	}
	var rest []refused
	for _, j := range jobs {
		if ctx.Err() != nil {
			return interrupted()
		}
		// Adopt comes before Observe: Observe feeds the account pool ("this job
		// exited"), which must not run for an agent that is about to be taken over
		// (the run copy of a job the pool does not know yet would be judged insecure).
		var aerr error
		if ad, ok := s.rt.(Adopter); ok {
			var adopted bool
			if adopted, aerr = ad.Adopt(ctx, j); adopted {
				errs = append(errs, s.adopted(ctx, j))
				continue
			}
		}
		if ctx.Err() != nil {
			return interrupted() // the refusal may only be the cancellation
		}
		if errors.Is(aerr, ErrHeldElsewhere) {
			errs = append(errs, fmt.Errorf("adopt job %s: %w", j.ID, aerr))
			continue
		}
		rest = append(rest, refused{j, aerr})
	}

	for _, r := range rest {
		if ctx.Err() != nil {
			return interrupted()
		}
		j, aerr := r.j, r.aerr
		// After a refusal, whatever is left of the job is untracked: it must not
		// count as alive, and the restart (or stop) below kills it. With no
		// refusal the probe runs first, so that a usage limit the agent hit before
		// it ended reaches the account pool.
		if aerr == nil || errors.Is(aerr, ErrTracked) {
			obs, err := s.probe.Observe(ctx, j)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if obs.ProcessAlive {
				continue
			}
			aerr = nil
		}
		reason := "reconcile: process gone after daemon restart"
		failure := ""
		if aerr != nil {
			failure = " (adopt failed: " + aerr.Error() + ")"
			// Returned so the daemon logs it.
			errs = append(errs, fmt.Errorf("adopt job %s: %w", j.ID, aerr))
		}
		if ctx.Err() != nil {
			return interrupted()
		}
		if j.ReconcileRestarts >= s.cfg.MaxReconcileRestarts {
			if err := s.rt.Stop(ctx, j); err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, s.move(ctx, j, job.Failed,
				fmt.Sprintf("crash loop: no progress across %d daemon restarts", j.ReconcileRestarts)+failure))
			continue
		}
		errs = append(errs, s.restart(ctx, j, reason+failure, job.EvReconciled))
	}
	if ctx.Err() != nil {
		return interrupted()
	}
	resume()
	return errors.Join(errs...)
}

// leftover records what KillLeftover did to a job that is not running.
func (s *Supervisor) leftover(ctx context.Context, j *job.Job, killed bool, kerr error) error {
	if kerr != nil {
		kerr = fmt.Errorf("leftover processes of job %s: %w", j.ID, kerr)
	}
	if (!killed && kerr == nil) || errors.Is(kerr, ErrHeldElsewhere) {
		return kerr
	}
	detail := "killed processes left over from an earlier daemon"
	switch {
	case !killed:
		detail = "could not kill processes left over from an earlier daemon: " + kerr.Error()
	case kerr != nil:
		detail += " (" + kerr.Error() + ")"
	}
	e := job.Event{JobID: j.ID, At: s.clock.Now(), Kind: job.EvLeftover, Detail: detail}
	return errors.Join(kerr, s.store.AddEvents(ctx, e))
}

// adopted records that j's running agent was taken over. It is not a restart and
// does not touch the restart counters or the job's state.
func (s *Supervisor) adopted(ctx context.Context, j *job.Job) error {
	e := job.Event{JobID: j.ID, At: s.clock.Now(), Kind: job.EvAdopted,
		Detail: "adopted the running agent after a daemon restart"}
	if err := s.store.Save(ctx, j, e); err != nil {
		return err
	}
	return s.toParent(ctx, j, e)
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
		if obs.ExitedOK && !obs.LimitHit {
			// Best effort: release the job's cgroup. The job is done either way, but a
			// failed Stop is reported (the tick logs it): something may still run.
			stopErr := s.rt.Stop(ctx, j)
			err := s.move(ctx, j, job.Done, "agent exited with status 0")
			if stopErr != nil {
				err = errors.Join(fmt.Errorf("stop finished job %s: %w", j.ID, stopErr), err)
			}
			return err
		}
		if !obs.LimitHit && j.Restarts >= s.cfg.MaxRestarts {
			if err := s.rt.Stop(ctx, j); err != nil {
				return err
			}
			return s.move(ctx, j, job.Failed, fmt.Sprintf("agent exited non-zero %d times", j.Restarts+1))
		}
		return s.restart(ctx, j, "process exited unexpectedly", job.EvRestart)
	}
	if obs.LastProgress.After(j.LastProgress) {
		j.LastProgress = obs.LastProgress
		j.ReconcileRestarts = 0
	}

	if obs.LimitHit {
		j.ResetAt = obs.ResetAt
		return s.move(ctx, j, job.SuspendedLimit, "usage limit")
	}

	if handed, err := s.checkContext(ctx, j, obs); err != nil || handed {
		return err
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

// checkContext applies the context guard (ARCHITECTURE §6.4). Soft and hard
// are recorded once per session; the hard threshold hands the job over to a
// fresh session once the agent's handoff is written and no tool is running, or
// HandoffGrace after the hard event.
// It reports true when it handed the job off, so the caller stops this tick.
func (s *Supervisor) checkContext(ctx context.Context, j *job.Job, obs Observation) (bool, error) {
	if obs.ContextWindow <= 0 || obs.ContextTokens <= 0 || j.Session == "" {
		return false, nil
	}
	now := s.clock.Now()
	ratio := float64(obs.ContextTokens) / float64(obs.ContextWindow)
	if ratio < s.cfg.ContextSoft {
		return false, nil
	}
	events, err := s.store.Events(ctx, j.ID)
	if err != nil {
		return false, err
	}
	old := j.Session
	detail := fmt.Sprintf("session=%s tokens=%d window=%d", old, obs.ContextTokens, obs.ContextWindow)
	record := func(kind string) error {
		e := job.Event{JobID: j.ID, At: now, Kind: kind, Detail: detail}
		if err := s.store.Save(ctx, j, e); err != nil {
			return err
		}
		return s.toParent(ctx, j, e)
	}

	if _, ok := findEvent(events, job.EvContextSoft, "session", old); !ok {
		if err := record(job.EvContextSoft); err != nil {
			return false, err
		}
	}
	if ratio < s.cfg.ContextHard {
		return false, nil
	}
	if _, done := findEvent(events, job.EvContextHandoff, "old", old); done {
		return false, nil // never hand off twice for one session
	}
	hardAt, ok := findEvent(events, job.EvContextHard, "session", old)
	if !ok {
		hardAt = now
		if err := record(job.EvContextHard); err != nil {
			return false, err
		}
	}
	// Hand off when the agent has written its handoff and no tool is running, or
	// when the grace period is over. Before that the agent was told (by the
	// PostToolUse guard) to write the handoff; cutting it off earlier would throw
	// away the better summary.
	ready := obs.HandoffReady && !obs.ToolRunning
	if !ready && now.Sub(hardAt) < s.cfg.HandoffGrace {
		return false, nil
	}

	if err := s.rt.Handoff(ctx, j); err != nil {
		return false, err
	}
	j.LastProgress = now
	e := job.Event{JobID: j.ID, At: now, Kind: job.EvContextHandoff, Detail: fmt.Sprintf("old=%s new=%s", old, j.Session)}
	if j.State == job.Stalled {
		return true, s.move(ctx, j, job.Running, "context handoff", e)
	}
	if err := s.store.Save(ctx, j, e); err != nil {
		return true, err
	}
	return true, s.toParent(ctx, j, e)
}

// findEvent returns the time of the first event of kind whose Detail has
// key=value as one of its space-separated fields.
func findEvent(events []job.Event, kind, key, value string) (time.Time, bool) {
	want := key + "=" + value
	for _, e := range events {
		if e.Kind != kind {
			continue
		}
		for _, f := range strings.Fields(e.Detail) {
			if f == want {
				return e.At, true
			}
		}
	}
	return time.Time{}, false
}

func (s *Supervisor) start(ctx context.Context, j *job.Job, reason string) error {
	if err := s.rt.Start(ctx, j); err != nil {
		if errors.Is(err, ErrPermanent) {
			// Retrying every tick cannot help: fail the job with the reason.
			return errors.Join(err, s.move(ctx, j, job.Failed, "refused: "+err.Error()))
		}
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
	var detail string
	if kind == job.EvReconciled {
		j.ReconcileRestarts++
		detail = fmt.Sprintf("reconcile restart %d: %s", j.ReconcileRestarts, reason)
	} else {
		j.Restarts++
		detail = fmt.Sprintf("restart %d: %s", j.Restarts, reason)
	}
	j.LastProgress = now
	e := job.Event{JobID: j.ID, At: now, Kind: kind, Detail: detail}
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
// A job without a parent has only the notifier to tell.
func (s *Supervisor) toParent(ctx context.Context, j *job.Job, e job.Event) error {
	if s.notify == nil {
		return nil
	}
	if j.ParentID != "" {
		self, err := s.causedBy(ctx, j.ParentID, e)
		if err != nil {
			return err
		}
		kind := job.EvChild
		if self {
			kind = job.EvChildSelf // the parent did this: nothing to tell it
		}
		pe := job.Event{JobID: j.ParentID, At: e.At, Kind: kind, Detail: j.ID + ": " + e.Detail}
		if err := s.store.AddEvents(ctx, pe); err != nil {
			return err
		}
	}
	return s.notify.Notify(ctx, j.ParentID, e)
}

// causedBy reports whether the job parentID caused the event e of its child:
// the operation runs in its name, or the child ended (or overran) while the
// parent was stopping it.
func (s *Supervisor) causedBy(ctx context.Context, parentID string, e job.Event) (bool, error) {
	if actor(ctx) == parentID {
		return true, nil
	}
	if e.Kind != job.EvState {
		return false, nil
	}
	if to, ok := job.TransitionTarget(e.Detail); !ok || !(to.Terminal() || to == job.Overrun) {
		return false, nil
	}
	by, err := s.store.StopActor(ctx, e.JobID)
	return by == parentID, err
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
