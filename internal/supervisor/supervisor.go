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
	// ActivityPending says Busy cannot be told yet: the counters can be read, but
	// there is no earlier sample to compare them with. Unknown is not idle. When
	// they cannot be read at all, both are false.
	ActivityPending bool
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
	// Nudge stops the process tree of a quiet job and resumes the session with
	// "report status and continue" (ADR-0006, addendum). Like Restart it does
	// nothing once ctx has ended or when someone else holds the session. An error
	// may mean the tree is already gone and nothing was started.
	Nudge(ctx context.Context, j *job.Job) error
	// Restart kills the process tree and resumes the session from the ledger.
	Restart(ctx context.Context, j *job.Job) error
	// Handoff kills the process tree and starts a NEW session whose first prompt
	// is a brief built from the old one. On success j.Session is the new id.
	Handoff(ctx context.Context, j *job.Job) error
	// Stop checkpoints and stops the job. A nil error means that nothing of the
	// job runs any more; it must be safe to call when nothing runs, whatever the
	// job's state, a job that was never launched included.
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

	// MaxLaunchFailures is how many launches in a row may fail before the job
	// fails; the wait between them doubles from LaunchBackoff up to
	// LaunchBackoffMax. Zero values get the defaults in New.
	MaxLaunchFailures int
	LaunchBackoff     time.Duration
	LaunchBackoffMax  time.Duration

	// MaxLimitStreak is how many limit suspensions in a row, without agent output
	// between them, a job survives before it fails; MaxLimitSuspensions caps all
	// of them since the job was queued. From the second in a row on, the resume
	// waits at least LimitBackoff, doubling up to LimitBackoffMax. Zero values get
	// the defaults in New.
	MaxLimitStreak      int
	MaxLimitSuspensions int
	LimitBackoff        time.Duration
	LimitBackoffMax     time.Duration

	// KillLockWait bounds how long a kill over the job socket waits for the job's
	// lock. Zero gets the default in New.
	KillLockWait time.Duration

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

		MaxLaunchFailures: 8,
		LaunchBackoff:     30 * time.Second,
		LaunchBackoffMax:  15 * time.Minute,

		MaxLimitStreak:      8,
		MaxLimitSuspensions: 100,
		LimitBackoff:        time.Minute,
		LimitBackoffMax:     30 * time.Minute,

		KillLockWait: time.Minute,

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
	locks  jobLocks
}

// New returns a supervisor.
func New(cfg Config, s *job.Store, c clock.Clock, p Probe, rt Runtime, n Notifier) *Supervisor {
	d := DefaultConfig()
	if cfg.MaxReconcileRestarts <= 0 {
		cfg.MaxReconcileRestarts = d.MaxReconcileRestarts
	}
	if cfg.MaxLaunchFailures <= 0 {
		cfg.MaxLaunchFailures = d.MaxLaunchFailures
	}
	if cfg.LaunchBackoff <= 0 {
		cfg.LaunchBackoff = d.LaunchBackoff
	}
	if cfg.LaunchBackoffMax <= 0 {
		cfg.LaunchBackoffMax = d.LaunchBackoffMax
	}
	if cfg.MaxLimitStreak <= 0 {
		cfg.MaxLimitStreak = d.MaxLimitStreak
	}
	if cfg.MaxLimitSuspensions <= 0 {
		cfg.MaxLimitSuspensions = d.MaxLimitSuspensions
	}
	if cfg.LimitBackoff <= 0 {
		cfg.LimitBackoff = d.LimitBackoff
	}
	if cfg.LimitBackoffMax <= 0 {
		cfg.LimitBackoffMax = d.LimitBackoffMax
	}
	if cfg.KillLockWait <= 0 {
		cfg.KillLockWait = d.KillLockWait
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
	unlock, err := s.locks.lock(ctx, sp.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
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

// ErrNoAccount is wrapped by a Runtime error when no account is free to run the
// job. If it comes from a call that stops the agent first (Nudge, Restart,
// Handoff), the agent is gone: the job waits for an account.
var ErrNoAccount = errors.New("no eligible account")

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
	by := actor(ctx)
	if by != "" {
		// A caller that hangs up must not drop its kill, waiting or half done.
		ctx = context.WithoutCancel(ctx)
	}
	op := func(j *job.Job) error { return s.cancel(ctx, j, by, reason) }
	if by == "" {
		return s.locked(ctx, id, op)
	}
	// The kill itself must not be dropped, but its wait for the job is bounded.
	wait, stop := context.WithTimeout(ctx, s.cfg.KillLockWait)
	defer stop()
	unlock, err := s.locks.lock(wait, id)
	if err != nil {
		return fmt.Errorf("job %s is busy, try the kill again: %w", id, err)
	}
	defer unlock()
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	return op(j)
}

func (s *Supervisor) cancel(ctx context.Context, j *job.Job, by, reason string) error {
	id := j.ID
	if !job.CanTransition(j.State, job.Cancelled) || j.State.Terminal() {
		return fmt.Errorf("%w: job %s is %s, cannot cancel", ErrInvalidState, id, j.State)
	}
	if by != "" {
		// Recorded before the stop: should the daemon die during it, whoever sees
		// the process gone must know who caused it.
		if err := s.store.SetStopActor(ctx, id, by); err != nil {
			return err
		}
	}
	err := s.move(ctx, j, job.Cancelled, reason)
	if by != "" && isStopError(err) { // the job was not cancelled: its end is news again
		err = errors.Join(err, s.store.ClearStopActor(ctx, id))
	}
	return err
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
			err := s.locked(ctx, j.ID, func(j *job.Job) error {
				if j.State.Active() {
					return nil // started meanwhile: not a leftover
				}
				killed, err := k.KillLeftover(ctx, j)
				if ctx.Err() != nil {
					return nil
				}
				return s.leftover(ctx, j, killed, err)
			})
			if ctx.Err() != nil {
				return interrupted()
			}
			errs = append(errs, err)
		}
	}

	// Adopt every job before any restart: a restart picks an account, and by then
	// each live agent's run copy must be held.
	type refused struct {
		id   string
		aerr error
	}
	var rest []refused
	for _, j := range jobs {
		if ctx.Err() != nil {
			return interrupted()
		}
		err := s.locked(ctx, j.ID, func(j *job.Job) error {
			if !j.State.Active() {
				return nil
			}
			// Adopt comes before Observe: Observe feeds the account pool ("this job
			// exited"), which must not run for an agent that is about to be taken over
			// (the run copy of a job the pool does not know yet would be judged insecure).
			var aerr error
			if ad, ok := s.rt.(Adopter); ok {
				var adopted bool
				if adopted, aerr = ad.Adopt(ctx, j); adopted {
					return s.adopted(ctx, j)
				}
			}
			if ctx.Err() != nil {
				return nil // the refusal may only be the cancellation
			}
			if errors.Is(aerr, ErrHeldElsewhere) {
				return fmt.Errorf("adopt job %s: %w", j.ID, aerr)
			}
			rest = append(rest, refused{j.ID, aerr})
			return nil
		})
		if ctx.Err() != nil {
			return interrupted()
		}
		errs = append(errs, err)
	}

	for _, r := range rest {
		if ctx.Err() != nil {
			return interrupted()
		}
		errs = append(errs, s.locked(ctx, r.id, func(j *job.Job) error {
			if !j.State.Active() {
				return nil
			}
			return s.reconcileRefused(ctx, j, r.aerr)
		}))
	}
	if ctx.Err() != nil {
		return interrupted()
	}
	resume()
	return errors.Join(errs...)
}

// reconcileRefused handles an active job that was not adopted.
func (s *Supervisor) reconcileRefused(ctx context.Context, j *job.Job, aerr error) error {
	// After a refusal, whatever is left of the job is untracked: it must not
	// count as alive, and the restart (or stop) below kills it. With no
	// refusal the probe runs first, so that a usage limit the agent hit before
	// it ended reaches the account pool.
	if aerr == nil || errors.Is(aerr, ErrTracked) {
		obs, err := s.probe.Observe(ctx, j)
		if err != nil {
			return err
		}
		if obs.ProcessAlive {
			return nil
		}
		aerr = nil
	}
	reason := "reconcile: process gone after daemon restart"
	failure := ""
	var errs []error
	if aerr != nil {
		failure = " (adopt failed: " + aerr.Error() + ")"
		// Returned so the daemon logs it.
		errs = append(errs, fmt.Errorf("adopt job %s: %w", j.ID, aerr))
	}
	if ctx.Err() != nil {
		return errors.Join(errs...)
	}
	if j.ReconcileRestarts >= s.cfg.MaxReconcileRestarts {
		return errors.Join(append(errs, s.move(ctx, j, job.Failed,
			fmt.Sprintf("crash loop: no progress across %d daemon restarts", j.ReconcileRestarts)+failure))...)
	}
	return errors.Join(append(errs, s.restart(ctx, j, reason+failure, job.EvReconciled))...)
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
		errs = append(errs, s.tickJob(ctx, j.ID, &active))
	}
	return errors.Join(errs...)
}

// tickJob evaluates one job, read again under its lock: the list it came from may
// be old by now. A job that a control operation holds is left for the next tick.
func (s *Supervisor) tickJob(ctx context.Context, id string, active *int) error {
	unlock, ok := s.locks.tryLock(id)
	if !ok {
		return nil
	}
	defer unlock()
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	switch j.State {
	case job.Queued:
		if s.cfg.MaxRunning > 0 && *active >= s.cfg.MaxRunning {
			return nil
		}
		if wait, err := s.backingOff(ctx, j.ID); err != nil || wait {
			return err
		}
		started, err := s.start(ctx, j, "started")
		if started {
			*active++
		}
		return err
	case job.SuspendedLimit, job.WaitingReset:
		return s.tickWaiting(ctx, j)
	case job.Running, job.Stalled, job.Overrun:
		return s.tickActive(ctx, j)
	}
	return nil
}

func (s *Supervisor) tickWaiting(ctx context.Context, j *job.Job) error {
	now := s.clock.Now()
	if j.State == job.SuspendedLimit {
		reason := "waiting for an account"
		if j.Reason == parkedNudge {
			reason = waitingNudge
		}
		if !j.ResetAt.IsZero() {
			reason = "waiting for limit reset at " + j.ResetAt.Format(time.RFC3339)
			c, err := s.limits(ctx, j.ID)
			if err != nil {
				return err
			}
			if c.assumed {
				reason = "waiting for assumed limit end at " + j.ResetAt.Format(time.RFC3339)
			}
		}
		return s.move(ctx, j, job.WaitingReset, reason)
	}
	if wait, err := s.backingOff(ctx, j.ID); err != nil || wait {
		return err
	}
	if wait, err := s.limitBackingOff(ctx, j.ID); err != nil || wait {
		return err
	}
	if !j.ResetAt.IsZero() && !now.Before(j.ResetAt.Add(s.cfg.ResetMargin)) {
		_, err := s.start(ctx, j, "limit reset")
		return err
	}
	if now.Sub(j.ProbedAt) >= s.cfg.ProbeEvery {
		j.ProbedAt = now
		if s.rt.CanResume(ctx, j) {
			_, err := s.start(ctx, j, "account available before reset")
			return err
		}
		return s.store.Save(ctx, j)
	}
	return nil
}

func (s *Supervisor) tickActive(ctx context.Context, j *job.Job) error {
	now := s.clock.Now()
	// First of all: nothing the job does, to its transcript or to a launch, may
	// keep this check from running.
	if maxRun := pick(j.MaxRuntime, s.cfg.MaxRuntime); maxRun > 0 {
		ran, err := s.activeTime(ctx, j, now)
		if err != nil {
			return err
		}
		if ran >= maxRun {
			return s.move(ctx, j, job.Failed, fmt.Sprintf("max runtime %s exceeded", maxRun))
		}
	}
	obs, err := s.probe.Observe(ctx, j)
	if err != nil {
		return err
	}
	// LastProgress is stamped at every launch, so anything newer is output of the
	// current run.
	if obs.LastProgress.After(j.LastProgress) {
		if err := s.agentProgressed(ctx, j.ID); err != nil {
			return err
		}
		j.LastProgress = obs.LastProgress
		j.ReconcileRestarts = 0
	}
	// A limit suspends the job whether or not the agent still runs.
	if obs.LimitHit {
		return s.limitHit(ctx, j, obs.ResetAt)
	}
	if !obs.ProcessAlive {
		if obs.ExitedOK {
			return s.move(ctx, j, job.Done, "agent exited with status 0")
		}
		if j.Restarts >= s.cfg.MaxRestarts {
			reason := fmt.Sprintf("agent exited non-zero %d times", j.Restarts+1)
			if j.State == job.Stalled {
				// The supervisor may have stopped it itself (a nudge whose launch failed).
				reason = fmt.Sprintf("stalled and no agent running after %d restarts", j.Restarts)
			}
			return s.move(ctx, j, job.Failed, reason)
		}
		return s.tickRestart(ctx, j, "process exited unexpectedly")
	}

	if handed, err := s.checkContext(ctx, j, obs); err != nil || handed {
		return err
	}

	runtime := now.Sub(j.StartedAt)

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
	// A pending tool call is not a hang before tool_timeout, however idle it looks:
	// it may wait for the network, a timer or a remote build.
	if obs.ToolRunning && now.Sub(obs.ToolStartedAt) < s.cfg.ToolTimeout {
		return s.store.Save(ctx, j)
	}
	// Work without a pending call (in the background): while the tree is busy, or
	// not yet known to be idle, wait up to tool_timeout since the last progress.
	if (obs.Busy || obs.ActivityPending) && idle < s.cfg.ToolTimeout {
		return s.store.Save(ctx, j)
	}

	// NudgedAt is set from the nudge until the next counted restart: one nudge
	// per restart cycle, whatever progress the job made in between.
	if j.NudgedAt.IsZero() {
		return s.nudge(ctx, j, idle)
	}
	if now.Sub(j.NudgedAt) < stallAfter {
		return s.store.Save(ctx, j)
	}
	if j.Restarts >= s.cfg.MaxRestarts {
		return s.move(ctx, j, job.Failed, fmt.Sprintf("still stalled after %d restarts", j.Restarts))
	}
	return s.tickRestart(ctx, j, "no progress after nudge")
}

// nudge uses the one nudge of the job's restart cycle.
func (s *Supervisor) nudge(ctx context.Context, j *job.Job, idle time.Duration) error {
	if wait, err := s.backingOff(ctx, j.ID); err != nil || wait {
		return errors.Join(err, s.store.Save(ctx, j))
	}
	// Recorded before acting: a daemon that dies during the nudge must not leave
	// the next one free to nudge again.
	j.Nudges++
	j.NudgedAt = s.clock.Now()
	if err := s.store.Save(ctx, j); err != nil {
		return err
	}
	nerr := s.rt.Nudge(ctx, j)
	if nerr != nil && (ctx.Err() != nil || errors.Is(nerr, ErrHeldElsewhere)) {
		// Shutting down, or not our job to touch: the nudge is not used up.
		j.Nudges--
		j.NudgedAt = time.Time{}
		return errors.Join(nerr, s.store.Save(context.WithoutCancel(ctx), j))
	}
	if errors.Is(nerr, ErrPermanent) {
		return errors.Join(nerr, s.move(ctx, j, job.Failed, "refused: "+nerr.Error()))
	}
	// Taken after the old process tree is gone: whatever it wrote while it was
	// stopped is not an answer to the nudge.
	now := s.clock.Now()
	j.NudgedAt = now
	detail := "stopped and resumed the agent, asking it to report status and continue"
	if errors.Is(nerr, ErrNoAccount) {
		// The agent is stopped; resuming it after the wait is the nudge's launch.
		e := job.Event{JobID: j.ID, At: now, Kind: job.EvNudge, Detail: "nudge: stopped the agent, no account free to resume it"}
		return errors.Join(nerr, s.awaitAccount(ctx, j, parkedNudge, e))
	}
	var cleared []job.Event
	var cerr error
	if nerr == nil {
		cleared, cerr = s.launchOK(ctx, j.ID)
	} else {
		// The nudge stays used: the next tick restarts a dead agent, and one that
		// is still alive is restarted after another stall_after.
		detail = "nudge failed: " + nerr.Error()
	}
	e := job.Event{JobID: j.ID, At: now, Kind: job.EvNudge, Detail: detail}
	events := append(cleared, e)
	var serr error
	if j.State == job.Stalled {
		serr = s.store.Save(ctx, j, events...)
	} else {
		reason := fmt.Sprintf("no progress for %s", idle.Round(time.Minute))
		serr = s.move(ctx, j, job.Stalled, reason, events...)
	}
	if nerr == nil || serr != nil {
		return errors.Join(nerr, cerr, serr)
	}
	return s.launchFailed(ctx, j, nerr)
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

	if wait, err := s.backingOff(ctx, j.ID); err != nil || wait {
		return false, err
	}
	if err := s.rt.Handoff(ctx, j); err != nil {
		if errors.Is(err, ErrNoAccount) {
			// The old agent is stopped; the handoff is tried again after the wait.
			e := job.Event{JobID: j.ID, At: now, Kind: job.EvRestart, Detail: "context handoff: stopped the agent, no account free"}
			return true, errors.Join(err, s.awaitAccount(ctx, j, parked, e))
		}
		return false, s.launchFailed(ctx, j, err)
	}
	j.LastProgress = now
	e := job.Event{JobID: j.ID, At: now, Kind: job.EvContextHandoff, Detail: fmt.Sprintf("old=%s new=%s", old, j.Session)}
	cleared, cerr := s.launchOK(ctx, j.ID)
	if j.State == job.Stalled {
		return true, errors.Join(cerr, s.move(ctx, j, job.Running, "context handoff", append(cleared, e)...))
	}
	if err := s.store.Save(ctx, j, append(cleared, e)...); err != nil {
		return true, errors.Join(cerr, err)
	}
	return true, errors.Join(cerr, s.toParent(ctx, j, e))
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

// start launches j and moves it to running. It reports whether an agent was
// started. The caller has waited out the backoff of failed launches.
func (s *Supervisor) start(ctx context.Context, j *job.Job, reason string) (bool, error) {
	launch := s.rt.Start
	if j.State == job.WaitingReset && j.Reason == waitingNudge {
		// The nudge stopped the agent and no account was free: this launch is the
		// nudge's, with its prompt.
		launch = s.rt.Nudge
	}
	if err := launch(ctx, j); err != nil {
		if errors.Is(err, ErrPermanent) {
			// Retrying cannot help: fail the job with the reason.
			return false, errors.Join(err, s.move(ctx, j, job.Failed, "refused: "+err.Error()))
		}
		return false, s.launchFailed(ctx, j, err)
	}
	now := s.clock.Now()
	j.LastProgress = now
	j.ResetAt, j.ProbedAt = time.Time{}, time.Time{}
	cleared, cerr := s.launchOK(ctx, j.ID)
	return true, errors.Join(cerr, s.move(ctx, j, job.Running, reason, cleared...))
}

// tickRestart is a restart decided by a timer: it waits out the backoff of
// failed launches. Reconcile does not, since its restart is also what kills the
// untracked processes of a job.
func (s *Supervisor) tickRestart(ctx context.Context, j *job.Job, reason string) error {
	wait, err := s.backingOff(ctx, j.ID)
	if err != nil {
		return err
	}
	if wait {
		return s.store.Save(ctx, j)
	}
	return s.restart(ctx, j, reason, job.EvRestart)
}

func (s *Supervisor) restart(ctx context.Context, j *job.Job, reason, kind string) error {
	rerr := s.rt.Restart(ctx, j)
	if errors.Is(rerr, ErrPermanent) {
		return errors.Join(rerr, s.move(ctx, j, job.Failed, "refused: "+rerr.Error()))
	}
	// Without a free account the agent is already stopped: the restart counts, and
	// its launch happens when the wait ends.
	noAccount := errors.Is(rerr, ErrNoAccount)
	if rerr != nil && !noAccount {
		return s.launchFailed(ctx, j, rerr)
	}
	now := s.clock.Now()
	var detail string
	if kind == job.EvReconciled {
		j.ReconcileRestarts++
		detail = fmt.Sprintf("reconcile restart %d: %s", j.ReconcileRestarts, reason)
	} else {
		j.Restarts++
		j.NudgedAt = time.Time{} // a new restart cycle may be nudged once
		detail = fmt.Sprintf("restart %d: %s", j.Restarts, reason)
	}
	e := job.Event{JobID: j.ID, At: now, Kind: kind, Detail: detail}
	if noAccount {
		return errors.Join(rerr, s.awaitAccount(ctx, j, parked, e))
	}
	j.LastProgress = now
	cleared, cerr := s.launchOK(ctx, j.ID)
	events := append(cleared, e)
	if j.State == job.Running {
		if err := s.store.Save(ctx, j, events...); err != nil {
			return errors.Join(cerr, err)
		}
		return errors.Join(cerr, s.toParent(ctx, j, e))
	}
	return errors.Join(cerr, s.move(ctx, j, job.Running, reason, events...))
}

// The reasons of a job that waits for an account with its agent stopped. Those
// of a nudge say which prompt the launch after the wait gets; only the
// supervisor writes the reason of a waiting job.
const (
	parked       = "no account free to resume the stopped agent"
	parkedNudge  = "no account free to resume the nudged agent"
	waitingNudge = "waiting for an account to resume the nudged agent"
)

// awaitAccount parks a job whose agent is stopped until an account is free: the
// waiting states of a usage limit, without a reset time. e records what stopped
// the agent and is saved even when the stop cannot be confirmed, with what the
// caller counted on j.
func (s *Supervisor) awaitAccount(ctx context.Context, j *job.Job, reason string, e job.Event) error {
	j.ResetAt, j.ProbedAt = time.Time{}, time.Time{}
	err := s.move(ctx, j, job.SuspendedLimit, reason, e)
	if isStopError(err) {
		return errors.Join(err, s.store.Save(ctx, j, e))
	}
	return err
}

// move transitions j, saves it with its events and tells the parent. It is the
// only way out of an active state: the process tree is stopped first (needsStop),
// and while that cannot be confirmed the job keeps its state, nothing of j or
// extra is saved, and the error is a stopError.
func (s *Supervisor) move(ctx context.Context, j *job.Job, to job.State, reason string, extra ...job.Event) error {
	if !job.CanTransition(j.State, to) {
		_, err := j.Transition(to, reason, s.clock.Now()) // for its error
		return err
	}
	if needsStop(j, to) {
		if err := s.stop(ctx, j, to); err != nil {
			return err
		}
	}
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
