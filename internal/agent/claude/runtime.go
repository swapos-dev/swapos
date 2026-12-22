// Package claude runs Claude Code as a SwapOS job agent: `claude -p` inside a
// cgroup v2 per job (ADR-0004, ADR-0006).
//
// Sessions belong to SwapOS: every account's config dir links its project
// directory and file history into one shared store, so a job can resume on a
// different account. The job's whole process tree lives in one cgroup, so a
// restart kills orphaned tools too (ADR-0004 spike 2, consequence 1).
package claude

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

var (
	// ErrBusy means a process is already running for the job or its session.
	ErrBusy = errors.New("claude: a process is already running for this job or session")
	// ErrNoAccount means no eligible account is free (ADR-0005).
	ErrNoAccount = fmt.Errorf("claude: %w", supervisor.ErrNoAccount)
	// ErrWorkdirRefused marks an OnWorkdir error that fails the job for good.
	ErrWorkdirRefused = errors.New("claude: working directory refused")
	// ErrNoSession means the job has no session to resume yet.
	ErrNoSession = errors.New("claude: job has no session yet")
	// ErrNotTracked means the runtime has no process record for the job.
	ErrNotTracked = errors.New("claude: job not tracked by this runtime")
)

// Prompts sent on resume and nudge.
const (
	ResumePrompt = "continue. Before you go on: your previous run was interrupted (limit, restart or crash). " +
		"If your last tool call shows '[Tool call interrupted…', check its effects before repeating it."
	NudgePrompt = "Report your status in 3 lines, then continue. " +
		"If your last tool call shows '[Tool call interrupted…', check its effects before repeating it."
)

// RunSpec describes how to run one job.
type RunSpec struct {
	Dir          string // working directory (the project)
	Prompt       string // first prompt of a new session
	Model        string
	AllowedTools []string
	Effort       string
	ExtraEnv     []string // KEY=VALUE
	Limits       cgroup.Limits
}

// AccountPicker chooses the account for a run (ADR-0005 implements it).
type AccountPicker interface {
	// Pick returns an eligible, free account for the job.
	Pick(ctx context.Context, j *job.Job) (account string, ok bool)
	// ConfigDir returns the CLAUDE_CONFIG_DIR of an account.
	ConfigDir(account string) string
}

// LimitViewer is an optional AccountPicker capability: a view of the accounts'
// usage that does not come from the jobs' transcripts.
type LimitViewer interface {
	// LimitContradicted reports that, going by such a view, the account is not at
	// a usage limit. Without a reading it reports false.
	LimitContradicted(account string) bool
}

// StaticAccount is a fixed single-account picker.
type StaticAccount struct {
	Name string
	Dir  string
}

// Pick implements AccountPicker.
func (s StaticAccount) Pick(context.Context, *job.Job) (string, bool) { return s.Name, s.Name != "" }

// ConfigDir implements AccountPicker.
func (s StaticAccount) ConfigDir(string) string { return s.Dir }

// RuntimeConfig holds everything the runtime needs; all of it is injected.
type RuntimeConfig struct {
	Binary   string // default "claude"
	Specs    func(jobID string) (RunSpec, error)
	Accounts AccountPicker
	Cgroups  CgroupFactory
	Store    string // shared session store root (ADR-0004)
	// LockDir holds the per-session flock files. Empty means <Store>/locks, which
	// is only acceptable while jobs share the daemon uid; with JobUID set it is
	// required and must be a root-only directory outside Store (ADR-0014:
	// <state_dir>/locks).
	LockDir string
	// JobUID, when set, is the uid of the job user (ADR-0014): the session store
	// and the directories the daemon makes in a config dir are handed to it. Nil
	// leaves every owner unchanged.
	JobUID *int
	// ConfigRoot opens the account's config dir as an *os.Root through the
	// root-owned handle chain (creds.Materializer.OpenConfigRoot). Required with
	// JobUID: the job-owned config dir is never opened by path.
	ConfigRoot func(account string) (*os.Root, error)
	Logs       string // per-job stdout/stderr directory root
	Clock      clock.Clock
	Starter    Starter
	// BaseEnv is the environment given to claude; nil means os.Environ().
	BaseEnv []string
	// Settings is inline JSON (or a file path) passed as `--settings` to every
	// run: the SwapOS hooks. Empty means no flag.
	Settings string
	// MCPConfig is inline JSON (or a file path) passed as `--mcp-config` to every
	// run: the MCP servers SwapOS adds (ADR-0015). Empty means no flag.
	MCPConfig string
	// PreApproved are tools added to every run's --allowedTools beside the job
	// spec's own; the stored spec is not changed.
	PreApproved []string
	// Interrupted lists sub-agents of the job that ended early, to re-launch.
	Interrupted func(jobID string) []string
	// Continuation returns the resume prompt built from the job's task ledger
	// (ledger.Continuation), or "" when there is nothing to say; the generic
	// ResumePrompt is used then. reason says why the job is resumed ("a usage
	// limit", "a stall", ...).
	Continuation func(jobID, reason string) string
	// LedgerBlock returns the fenced ledger block (ledger.Block) appended to a
	// context-handoff brief when the agent wrote no handoff of its own. Nil or ""
	// adds nothing.
	LedgerBlock func(jobID string) string
	// HandoffFile returns where the agent was asked to write its handoff for a
	// session (ctxguard.HandoffPath; injected because ctxguard imports this
	// package). Nil means "no agent-written handoff": the fallback is used.
	HandoffFile func(session string) (string, error)
	// HandoffEnricher returns extra text (e.g. memory hits) to append to the
	// brief of a new session. Best effort: its error is ignored. Nil by default.
	// TODO(SWAPOS-40): wire the memory pre-fetch (ADR-0007 L2) here.
	HandoffEnricher func(ctx context.Context, j *job.Job, handoff string) (string, error)

	// JobUser, when non-nil, runs every agent process tree as that user with no
	// supplementary groups and no_new_privs, started directly inside its cgroup;
	// without a cgroup fd the job is refused (ADR-0014 §1). It needs ExecHelper
	// (absolute path of the `swapos` binary) and Binary as an absolute path.
	JobUser    *JobUser
	ExecHelper string
	// JobDirs, when non-nil, gives every job its own HOME and SWAPOS_STATE_DIR
	// (ADR-0014 §2). Set it together with JobUser.
	JobDirs *JobDirs
	// CheckWorkdir, when set, vets the job's working directory at every start; a
	// failure is a permanent refusal (the job fails with the reason).
	CheckWorkdir func(dir string) error
	// OnWorkdir, when set, is called at every start with the job's working
	// directory: the daemon records the resolved directory at the first start and
	// checks the containment of child jobs (ADR-0014 §6). It returns the verified
	// directory, open; the runtime starts the agent from that handle and checks
	// the process's cwd against it. An error wrapping ErrWorkdirRefused fails the
	// job; any other error is retried. A nil result means "no handle": the
	// runtime then uses the path as before.
	OnWorkdir func(jobID, dir string) (*VerifiedDir, error)
	// ResolvedDir, when set, returns the resolved working directory recorded for
	// a job at its first start (the path its session is filed under), or
	// job.ErrNotFound before there is one. Transcript uses it, since the spec may
	// name the directory through a symlink.
	ResolvedDir func(jobID string) (string, error)

	// Acquire, when set, hands the account's run copy to the job and returns its
	// CLAUDE_CONFIG_DIR and a release (creds.Materializer.Acquire). The runtime
	// holds one lease per job and calls release exactly once, when the job's whole
	// process tree is gone (the agent has exited and its cgroup is empty, or Stop,
	// or a kill for a restart). A restart acquires again. Nil means the picker's
	// ConfigDir is used as is.
	Acquire func(ctx context.Context, account string) (configDir string, release func() error, err error)
	// OnReleaseError is told about a release that failed (the run copy is kept).
	OnReleaseError func(jobID, account string, err error)

	// ProcRoot is the procfs mount Adopt reads; empty means /proc. Tests point it at
	// a fake tree.
	ProcRoot string
	// Attacher takes a handle (a pidfd) on a process the runtime did not start, for
	// Adopt. Nil means the Linux pidfd attacher.
	Attacher Attacher
	// AdoptTimeout bounds each read of a job process's /proc entries in Adopt (a
	// hostile process can make them block); default 5s.
	AdoptTimeout time.Duration

	StopGrace   time.Duration // SIGTERM → cgroup kill; default 10s
	KillTimeout time.Duration // wait for an empty cgroup; default 30s

	// OnReapEvent is told about the reaper's retries of a kill that failed
	// (SWAPOS-75): once when it starts retrying and once when it gives up (the run
	// copy is then kept until the processes die by themselves). It is not called
	// per try, so a process that cannot be killed does not flood the log.
	OnReapEvent func(jobID, account, detail string)
	// ReapKillGap is the wait before the first retry (it doubles per try up to
	// reapKillGapMax); ReapKillTries bounds the retries per failure. Defaults 2s, 12.
	ReapKillGap   time.Duration
	ReapKillTries int
}

const reapKillGapMax = time.Minute

// killRetry is the reaper's state for a job whose kill failed: the tree may still
// have processes, and nothing else will ask again once the job has moved on.
type killRetry struct {
	tries  int
	next   time.Time
	gaveUp bool
}

type jobEntry struct {
	cg      Cgroup
	proc    Process
	session string
	flock   *sessionLock
	started time.Time
	done    chan struct{} // closed when proc has exited
	exitErr error
	// adopted: the process was started by an earlier daemon; started is when it
	// was taken over, not when its run began.
	adopted bool
}

func (e *jobEntry) running() bool {
	if e == nil || e.done == nil {
		return false
	}
	select {
	case <-e.done:
		return false
	default:
		return true
	}
}

// Runtime implements supervisor.Runtime for Claude Code.
type Runtime struct {
	cfg RuntimeConfig

	mu       sync.Mutex
	jobs     map[string]*jobEntry
	sessions map[string]string // session id → job id, while a process runs
	leases   map[string]*lease // job id → the account run copy it holds (Acquire)
	// fresh holds the id of a job's new session while its launches fail, so that
	// retries do not each leave a session's directories behind. It is lost with
	// the daemon, which leaves at most one such set per job and restart.
	fresh map[string]freshSession
	holds int           // HoldReleases calls not yet resumed
	held  []heldRelease // releases queued while held
	// claims holds, per job and account, until when a limit that suspended the
	// job on that account was said to last (see CanResume). In memory only.
	claims map[string]map[string]time.Time
	// killRetries holds the jobs whose kill failed (killAndWait): Reap retries the
	// kill for them, bounded, until the cgroup is empty.
	killRetries map[string]*killRetry
	// starting counts the launches in progress per job (from the session claim, before
	// any lease): a kill retry never runs while one is.
	starting map[string]int
}

// freshSession is a new session that no launch has succeeded with yet.
type freshSession struct {
	id string
	// transcript is where the agent would file the session; empty while no
	// attempt got far enough to start a process.
	transcript string
}

type heldRelease struct {
	jobID string
	l     *lease
}

// lease is the one hold a job has on its account's run copy.
type lease struct {
	account   string
	dir       string
	release   func() error
	launching bool // a start is in progress: nobody else may release it
}

var _ supervisor.Runtime = (*Runtime)(nil)

// NewRuntime returns a runtime. Missing optional fields get defaults.
func NewRuntime(cfg RuntimeConfig) *Runtime {
	if cfg.Binary == "" && cfg.JobUser == nil {
		cfg.Binary = "claude"
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Starter == nil {
		cfg.Starter = ExecStarter{}
	}
	if cfg.Attacher == nil {
		cfg.Attacher = PidfdAttacher{}
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = 10 * time.Second
	}
	if cfg.KillTimeout == 0 {
		cfg.KillTimeout = 30 * time.Second
	}
	if cfg.ReapKillGap <= 0 {
		cfg.ReapKillGap = 2 * time.Second
	}
	if cfg.ReapKillTries <= 0 {
		cfg.ReapKillTries = 12
	}
	return &Runtime{cfg: cfg, jobs: map[string]*jobEntry{}, sessions: map[string]string{},
		leases: map[string]*lease{}, fresh: map[string]freshSession{},
		claims: map[string]map[string]time.Time{}, killRetries: map[string]*killRetry{}, starting: map[string]int{}}
}

// Start launches a new session (j.Session empty) or resumes j.Session.
func (r *Runtime) Start(ctx context.Context, j *job.Job) error {
	if j.Session == "" {
		return r.launch(ctx, j, "")
	}
	reason := "an interruption"
	switch j.State {
	case job.SuspendedLimit, job.WaitingReset:
		reason = "a usage limit"
	case job.Stalled:
		reason = "a stall"
	}
	return r.launch(ctx, j, r.resumePrompt(j.ID, reason))
}

// Nudge stops the job's process tree and resumes the session asking for a status
// report: `claude -p` takes no input while it runs, and two of them on one
// session fork its history. The guards are Restart's. When the launch fails the
// old tree is already gone and nothing runs.
func (r *Runtime) Nudge(ctx context.Context, j *job.Job) error {
	if j.Session == "" {
		return ErrNoSession
	}
	if err := r.killForResume(ctx, j); err != nil {
		return err
	}
	return r.launch(ctx, j, NudgePrompt)
}

// Restart kills the job's cgroup, waits until it is empty and resumes. It does
// nothing when ctx has ended (running jobs survive a shutdown) or when another
// process holds the job's session.
func (r *Runtime) Restart(ctx context.Context, j *job.Job) error {
	if err := r.killForResume(ctx, j); err != nil {
		return err
	}
	return r.Start(ctx, j)
}

// killForResume kills the job's process tree ahead of a new run of its session.
// A nil error means the tree is gone and ctx has not ended.
func (r *Runtime) killForResume(ctx context.Context, j *job.Job) error {
	if err := r.prepareKill(ctx, j); err != nil {
		return err
	}
	if err := r.killAndWait(ctx, j.ID); err != nil {
		return err
	}
	return ctx.Err() // shutting down meanwhile: start nothing
}

// Handoff kills the job's process tree and starts a NEW session whose first
// prompt is the brief (agent-written handoff file, else a deterministic summary
// of the old transcript). On success j.Session is the new session id; on failure
// it is left as the old one so the supervisor can still restart it.
func (r *Runtime) Handoff(ctx context.Context, j *job.Job) error {
	old := j.Session
	if old == "" {
		return ErrNoSession
	}
	if err := checkID("session", old); err != nil {
		return err
	}
	transcript, err := r.Transcript(j)
	if err != nil {
		return err
	}
	if err := r.killAndWait(ctx, j.ID); err != nil {
		return err
	}
	brief, err := r.buildBrief(ctx, j, old, transcript)
	if err != nil {
		return err
	}
	j.Session = ""
	if err := r.launchWith(ctx, j, brief, true); err != nil {
		j.Session = old
		return err
	}
	return nil
}

// Stop sends SIGTERM to the agent, then kills the cgroup after StopGrace, and
// removes it. It does nothing when another process holds the job's session.
// A nil error means nothing of the job runs. It is safe to call when nothing
// does, also for a job that was never launched.
func (r *Runtime) Stop(ctx context.Context, j *job.Job) error {
	if none, err := r.neverRan(ctx, j); err != nil || none {
		return err
	}
	if err := r.prepareKill(ctx, j); err != nil {
		return err
	}
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e.running() {
		_ = e.proc.Signal(sigterm)
		select {
		case <-e.done:
		case <-time.After(r.cfg.StopGrace):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := r.killAndWait(ctx, j.ID); err != nil {
		return err
	}
	cg, err := r.group(j.ID)
	if err != nil {
		return err
	}
	if err := cg.Remove(); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.jobs, j.ID)
	delete(r.fresh, j.ID)
	r.mu.Unlock()
	return nil
}

// neverRan handles a Stop of a job this runtime has no record of and that has no
// cgroup: there is nothing to kill, and no cgroup is created just to find that
// out (a job whose limits cannot be applied could otherwise not be cancelled).
// A session held elsewhere is still refused.
func (r *Runtime) neverRan(ctx context.Context, j *job.Job) (bool, error) {
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e != nil || r.cfg.Cgroups == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, exists, err := r.cfg.Cgroups.Lookup(j.ID); err != nil || exists {
		return false, err
	}
	if err := r.checkSessionFree(j); err != nil {
		return false, err
	}
	r.forceRelease(j.ID)
	r.mu.Lock()
	delete(r.fresh, j.ID)
	r.mu.Unlock()
	return true, nil
}

// CanResume reports whether an eligible account is free now. The supervisor asks
// while a job waits, also before the reset time of its limit. Until that time, an
// account the job was suspended on counts as free only when the picker has its
// own view that says so (LimitViewer): a pick alone does not, because a picker
// without usage readings forgets a limit long before its reset, and the job
// would run into a real limit again and again until the supervisor fails it.
// Any other account is free as soon as it is picked.
func (r *Runtime) CanResume(ctx context.Context, j *job.Job) bool {
	account, ok := r.cfg.Accounts.Pick(ctx, j)
	if !ok {
		return false
	}
	if !r.claimStands(j, account) {
		return true
	}
	v, ok := r.cfg.Accounts.(LimitViewer)
	return ok && v.LimitContradicted(account)
}

// claimStands notes the limit j waits for and reports whether one noted for the
// account has not reached its reset time yet.
func (r *Runtime) claimStands(j *job.Job, account string) bool {
	now := r.cfg.Clock.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, byAccount := range r.claims {
		for a, until := range byAccount {
			if !until.After(now) {
				delete(byAccount, a)
			}
		}
		if len(byAccount) == 0 {
			delete(r.claims, id)
		}
	}
	if j.Account != "" && j.ResetAt.After(now) {
		if r.claims[j.ID] == nil {
			r.claims[j.ID] = map[string]time.Time{}
		}
		r.claims[j.ID][j.Account] = j.ResetAt
	}
	return r.claims[j.ID][account].After(now)
}

// Alive reports whether the job has a running agent process, or had one this
// runtime tracked and its cgroup is still populated. A job without a process
// record (only its cgroup is known, e.g. after a failed adoption) is not alive:
// whatever is left in the cgroup is untracked and is killed before the next start.
func (r *Runtime) Alive(j *job.Job) bool {
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e == nil || e.done == nil {
		return false
	}
	if e.running() {
		return true
	}
	p, err := e.cg.Populated()
	if err == nil && !p {
		r.maybeRelease(j.ID, nil) // orphaned tools may have been the last holders
	}
	return err == nil && p
}

// Stats returns cumulative CPU µs and I/O bytes of the job's cgroup.
func (r *Runtime) Stats(j *job.Job) (cpuUsec, ioBytes uint64, err error) {
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e == nil {
		return 0, 0, ErrNotTracked
	}
	return e.cg.Stats()
}

// Exit reports whether the job's last process has exited, and how.
func (r *Runtime) Exit(j *job.Job) (exited bool, err error) {
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e == nil || e.done == nil || e.running() {
		return false, nil
	}
	return true, e.exitErr
}

// RunStartedAt returns when the job's current run began, or zero when that is
// not known: no process record, or a process adopted from an earlier daemon.
func (r *Runtime) RunStartedAt(j *job.Job) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.jobs[j.ID]; e != nil && !e.adopted {
		return e.started
	}
	return time.Time{}
}

// StartedAt returns when the job's last process was started.
func (r *Runtime) StartedAt(j *job.Job) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.jobs[j.ID]; e != nil {
		return e.started
	}
	return time.Time{}
}

func (r *Runtime) resumePrompt(jobID, reason string) string {
	p := ResumePrompt
	if r.cfg.Continuation != nil {
		if c := r.cfg.Continuation(jobID, reason); c != "" {
			p = c
		}
	}
	if r.cfg.Interrupted != nil {
		if subs := r.cfg.Interrupted(jobID); len(subs) > 0 {
			p += "\n\nThese sub-agents ended early; re-launch them if their work is still needed:\n- " +
				strings.Join(subs, "\n- ")
		}
	}
	return p
}

// group returns the job's cgroup, creating it (idempotently) when the runtime
// has no record, e.g. after a daemon restart.
func (r *Runtime) group(jobID string) (Cgroup, error) {
	r.mu.Lock()
	if e := r.jobs[jobID]; e != nil && e.cg != nil {
		cg := e.cg
		r.mu.Unlock()
		return cg, nil
	}
	r.mu.Unlock()
	spec, err := r.cfg.Specs(jobID)
	if err != nil {
		return nil, err
	}
	cg, err := r.cfg.Cgroups.Create(jobID, spec.Limits)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.jobs[jobID]; e != nil {
		e.cg = cg
	} else {
		r.jobs[jobID] = &jobEntry{cg: cg}
	}
	return cg, nil
}

// killAndWait kills the whole cgroup and waits for it and the agent process to go.
// A failure is remembered for the reaper, which retries the kill on later ticks
// (a Stop that failed leaves nobody else to ask again once the job has moved on).
func (r *Runtime) killAndWait(ctx context.Context, jobID string) (err error) {
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch {
		case err == nil:
			delete(r.killRetries, jobID)
		case ctx.Err() == nil && (r.killRetries[jobID] == nil || r.killRetries[jobID].gaveUp):
			// A new failed Stop starts the retries afresh, also after the reaper gave up.
			r.killRetries[jobID] = &killRetry{next: r.cfg.Clock.Now().Add(r.cfg.ReapKillGap)}
		}
	}()
	cg, err := r.group(jobID)
	if err != nil {
		return err
	}
	if err := cg.Kill(); err != nil {
		return fmt.Errorf("claude: kill cgroup of %s: %w", jobID, err)
	}
	wctx, cancel := context.WithTimeout(ctx, r.cfg.KillTimeout)
	defer cancel()
	if err := cg.WaitEmpty(wctx); err != nil {
		return fmt.Errorf("claude: cgroup of %s not empty: %w", jobID, err)
	}
	r.mu.Lock()
	e := r.jobs[jobID]
	r.mu.Unlock()
	if e.running() {
		if _, noTree := cg.(noopGroup); noTree {
			// Without cgroups Kill does nothing: kill the agent, and with it its
			// process group (ProcSpec.KillGroup).
			_ = e.proc.Signal(sigkill)
		}
		select {
		case <-e.done:
		case <-wctx.Done():
			return fmt.Errorf("claude: process of %s not reaped: %w", jobID, wctx.Err())
		}
	}
	r.forceRelease(jobID) // the whole tree is gone: give the run copy back
	return nil
}

// launch starts `claude -p` for j. prompt == "" means a new session.
func (r *Runtime) launch(ctx context.Context, j *job.Job, prompt string) error {
	return r.launchWith(ctx, j, prompt, false)
}

// launchWith is launch; with freshPrompt a new session (j.Session == "") starts
// with prompt instead of RunSpec.Prompt.
func (r *Runtime) launchWith(ctx context.Context, j *job.Job, prompt string, freshPrompt bool) error {
	c := r.cfg
	if c.Specs == nil || c.Accounts == nil || c.Cgroups == nil || c.Store == "" || c.Logs == "" {
		return errors.New("claude: runtime config incomplete (Specs, Accounts, Cgroups, Store, Logs)")
	}
	if err := checkID("job id", j.ID); err != nil {
		return err
	}
	spec, err := c.Specs(j.ID)
	if err != nil {
		return err
	}
	if c.JobUser != nil && c.JobDirs == nil {
		// Without per-job HOME and state dirs a job user would share the daemon's.
		return permanent(errors.New("claude: job_user is set but no per-job directories are configured"))
	}

	session := j.Session
	newSession := session == ""
	if newSession {
		if session, err = r.newSessionID(j.ID); err != nil {
			return err
		}
	}
	if err := checkID("session", session); err != nil {
		return err
	}

	// One process per session: in-memory registry first, then the flock.
	r.mu.Lock()
	if r.jobs[j.ID].running() || r.sessions[session] != "" {
		r.mu.Unlock()
		return ErrBusy
	}
	r.sessions[session] = j.ID
	// Marked before the lease exists, so a kill retry never runs beside a start.
	r.starting[j.ID]++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.starting[j.ID]--; r.starting[j.ID] <= 0 {
			delete(r.starting, j.ID)
		}
		r.mu.Unlock()
	}()
	lockDir, owner, err := r.lockSetup()
	if err != nil {
		r.unregister(session)
		return err
	}
	fl, err := acquireFileLock(lockDir, session)
	if err != nil {
		r.unregister(session)
		return err
	}
	started := false
	defer func() {
		if !started {
			fl.release()
			r.unregister(session)
		}
	}()

	// Never start beside processes this runtime does not track (left by an earlier
	// daemon): kill them first. This comes before an account is picked: such a
	// process may hold the account's run copy, which Pick would then reject.
	if _, _, err := r.killUntracked(ctx, j.ID, j.Account); err != nil {
		return err
	}

	if c.CheckWorkdir != nil {
		// Repeats the submit-time check: the directory may have changed hands since.
		if err := c.CheckWorkdir(spec.Dir); err != nil {
			return permanent(fmt.Errorf("working directory is not usable by the job user: %w", err))
		}
	}
	var vdir *VerifiedDir
	if c.OnWorkdir != nil {
		vd, err := c.OnWorkdir(j.ID, spec.Dir)
		if err != nil {
			if errors.Is(err, ErrWorkdirRefused) {
				return permanent(err)
			}
			return err
		}
		if vd != nil {
			// Everything below works on the verified directory, never on the name
			// the job could have re-pointed since: the links use its resolved
			// path and the child starts from the open handle.
			defer vd.File.Close()
			vdir = vd
			spec.Dir = vd.Path
		}
	}
	account, ok := c.Accounts.Pick(ctx, j)
	if !ok {
		return ErrNoAccount
	}
	configDir := c.Accounts.ConfigDir(account)
	if configDir == "" && c.Acquire == nil {
		return fmt.Errorf("claude: account %q has no config dir", account)
	}
	if newSession && !freshPrompt {
		prompt = spec.Prompt
	}

	if c.Acquire != nil {
		dir, err := r.takeLease(ctx, j.ID, account)
		if err != nil {
			return err
		}
		configDir = dir
		defer func() {
			r.leaseSettled(j.ID)
			// Nothing runs (failed launch), or the agent already exited while the
			// launch was still marked in progress (its own release was skipped):
			// release now if the tree is gone. A running agent keeps the lease.
			r.maybeRelease(j.ID, nil)
		}()
	}
	if err := r.links(account, configDir, spec.Dir, session, owner); err != nil {
		return err
	}
	cg, err := r.group(j.ID)
	if err != nil {
		return err
	}
	if newSession {
		// From here on a process may run, and may file the session.
		r.mu.Lock()
		r.fresh[j.ID] = freshSession{id: session, transcript: filepath.Join(c.Store, Slug(spec.Dir), session+".jsonl")}
		r.mu.Unlock()
	}
	stdout, stderr, err := r.openLogs(j.ID)
	if err != nil {
		return err
	}
	defer stdout.Close()
	defer stderr.Close()
	// Where this run's output begins, for an adoption by a later daemon.
	if err := r.saveRunOffset(j.ID, session, stdout); err != nil {
		return fmt.Errorf("claude: record log offset: %w", err)
	}
	dir, err := cg.OpenDir()
	if err != nil {
		return fmt.Errorf("claude: open cgroup: %w", err)
	}
	if dir != nil {
		defer dir.Close()
	}

	if c.JobUser != nil && c.Binary == "" {
		return permanent(errors.New("claude: the agent binary was not found when swaposd started; install it and restart swaposd"))
	}
	if c.JobUser != nil && (dir == nil || c.ExecHelper == "") {
		if c.ExecHelper == "" {
			return permanent(errors.New("claude: job_user is set but the swapos helper binary is unknown"))
		}
		return ErrNoCgroupFD
	}
	var home, state string
	if c.JobDirs != nil {
		if home, state, err = c.JobDirs.Ensure(j.ID); err != nil {
			return err
		}
	}
	env, err := r.envFor(j.ID, spec, configDir, home, state)
	if err != nil {
		return err
	}

	ps := ProcSpec{
		Args:      r.argv(spec, prompt, session, newSession),
		Dir:       spec.Dir,
		Env:       env,
		Stdout:    stdout,
		Stderr:    stderr,
		CgroupDir: dir,
	}
	// Without cgroups the process group is all there is of the tree.
	_, ps.KillGroup = cg.(noopGroup)
	if vdir != nil {
		ps.DirFile = vdir.File
	}
	if c.JobUser != nil {
		ps.Credential, ps.ExecHelper = c.JobUser.credential(), c.ExecHelper
	}
	p, err := c.Starter.Start(ps)
	if err != nil {
		return fmt.Errorf("claude: start: %w", err)
	}
	if c.JobUser != nil && !p.InCgroup() {
		// Never leave a job-user process outside its cgroup.
		_ = p.Signal(sigkill)
		_ = p.Wait()
		return ErrNoCgroupFD
	}
	if dir != nil && !p.InCgroup() {
		if err := cg.AddProc(p.PID()); err != nil {
			_ = p.Signal(sigkill)
			_ = p.Wait()
			return fmt.Errorf("claude: move pid %d into cgroup: %w", p.PID(), err)
		}
	}
	if vdir != nil {
		if res := waitCwd(p.PID(), vdir.File, ps.helper(), cwdCheckWait); res != cwdOK {
			// Not confirmed in the verified directory: never let it run.
			_ = cg.Kill()
			_ = p.Signal(sigkill)
			_ = p.Wait()
			if res == cwdElsewhere {
				return permanent(fmt.Errorf("%w: the process did not start in the verified working directory", ErrWorkdirRefused))
			}
			// A timeout proves nothing: the start is tried again.
			return fmt.Errorf("claude: the working directory of job %s was not confirmed within %s", j.ID, cwdCheckWait)
		}
	}

	e := &jobEntry{cg: cg, proc: p, session: session, flock: fl, started: c.Clock.Now(), done: make(chan struct{})}
	r.mu.Lock()
	r.jobs[j.ID] = e
	delete(r.killRetries, j.ID) // a new run: a retried kill must never hit it
	if newSession {
		delete(r.fresh, j.ID)
	}
	r.mu.Unlock()
	started = true
	j.Session, j.Account = session, account
	go func() {
		e.exitErr = p.Wait()
		fl.release()
		r.unregister(session)
		close(e.done)
		r.maybeRelease(j.ID, e) // the agent is gone; its tools may not be
	}()
	return nil
}

// newSessionID returns the id for a new session of the job: the one of its last
// failed launch, unless a process of that attempt got as far as writing the
// transcript. Claude Code does not start a new session under a used id.
func (r *Runtime) newSessionID(jobID string) (string, error) {
	r.mu.Lock()
	f, ok := r.fresh[jobID]
	r.mu.Unlock()
	if ok {
		if f.transcript == "" {
			return f.id, nil
		}
		// Only a plain "does not exist" makes the id free; the store is job-writable,
		// and the worst a job does by planting the file is get another id.
		if _, err := os.Lstat(f.transcript); errors.Is(err, fs.ErrNotExist) {
			return f.id, nil
		}
	}
	id, err := newUUID()
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.fresh[jobID] = freshSession{id: id}
	r.mu.Unlock()
	return id, nil
}

// lockSetup returns the session-lock directory and the owner of the store's
// subdirectories, after the checks ADR-0014 needs with a job user.
func (r *Runtime) lockSetup() (lockDir string, owner int, err error) {
	c := r.cfg
	owner, lockDir = noOwner, c.LockDir
	if c.JobUID != nil {
		owner = *c.JobUID
		if lockDir == "" {
			return "", 0, errors.New("claude: JobUID needs a root-only LockDir outside the session store")
		}
		if c.ConfigRoot == nil {
			return "", 0, errors.New("claude: JobUID needs ConfigRoot (creds.Materializer.OpenConfigRoot)")
		}
	}
	if lockDir == "" {
		lockDir = filepath.Join(c.Store, "locks")
	} else if err := checkLockDir(lockDir, c.Store); err != nil {
		return "", 0, err
	}
	return lockDir, owner, nil
}

// takeLease returns the account's config dir for a launch of job, acquiring the
// run copy unless the job already holds it for this account. The lease is marked
// as launching until leaseSettled, so no exit or probe releases it meanwhile.
func (r *Runtime) takeLease(ctx context.Context, jobID, account string) (string, error) {
	r.mu.Lock()
	l := r.leases[jobID]
	if l != nil && l.account == account {
		l.launching = true
		r.mu.Unlock()
		return l.dir, nil
	}
	r.mu.Unlock()
	if l != nil {
		// The job moves to another account. The agent is not running, but tools it
		// left behind may still hold the old copy: kill the cgroup and wait until it
		// is empty (killAndWait then releases the old lease). If that fails the
		// launch fails and is retried; the old copy is never released under a live
		// process.
		if err := r.killAndWait(ctx, jobID); err != nil {
			return "", fmt.Errorf("claude: job %s: previous account %q is still in use: %w", jobID, l.account, err)
		}
		r.forceRelease(jobID) // idempotent
	}
	dir, release, err := r.cfg.Acquire(ctx, account)
	if err != nil {
		return "", err
	}
	if dir == "" || release == nil {
		if release != nil {
			_ = release()
		}
		return "", fmt.Errorf("claude: account %q: acquire returned no config dir", account)
	}
	r.mu.Lock()
	r.leases[jobID] = &lease{account: account, dir: dir, release: release, launching: true}
	r.mu.Unlock()
	return dir, nil
}

func (r *Runtime) leaseSettled(jobID string) {
	r.mu.Lock()
	if l := r.leases[jobID]; l != nil {
		l.launching = false
	}
	r.mu.Unlock()
}

// tracked reports whether this runtime has (had) a process record for the job.
func (r *Runtime) tracked(jobID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.jobs[jobID]
	return e != nil && e.done != nil
}

// killUntracked kills the job's cgroup when it is populated and this runtime has
// no process record for the job: leftovers of an earlier daemon. The run copy of
// account (the one the job last ran on) is held first, so that releasing it after
// the kill gives it back properly; leaseErr says that this failed, which does not
// stop the kill. Nothing is killed once ctx has ended.
func (r *Runtime) killUntracked(ctx context.Context, jobID, account string) (killed bool, leaseErr, err error) {
	if r.tracked(jobID) {
		return false, nil, nil
	}
	cg, err := r.group(jobID)
	if err != nil {
		return false, nil, err
	}
	populated, perr := cg.Populated()
	if perr == nil && !populated {
		return false, nil, nil
	}
	// Populated, or unknown: unknown is not empty.
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	if r.cfg.Acquire != nil && account != "" {
		if _, aerr := r.takeLease(ctx, jobID, account); aerr != nil {
			leaseErr = fmt.Errorf("claude: job %s: hold the run copy of account %q: %w", jobID, account, aerr)
		} else {
			r.leaseSettled(jobID)
		}
	}
	if err := ctx.Err(); err != nil {
		return false, leaseErr, err // shutting down: leave it running
	}
	if err := r.killAndWait(ctx, jobID); err != nil {
		return false, leaseErr, err
	}
	return true, leaseErr, nil
}

// checkSessionFree refuses (ErrBusy, supervisor.ErrHeldElsewhere) when the job's
// session lock is held by someone other than this runtime, for example a second
// daemon: that job is not ours to kill.
func (r *Runtime) checkSessionFree(j *job.Job) error {
	if j.Session == "" || (r.cfg.Store == "" && r.cfg.LockDir == "") {
		return nil
	}
	r.mu.Lock()
	ours := r.jobs[j.ID].running() || r.sessions[j.Session] != ""
	r.mu.Unlock()
	if ours {
		return nil
	}
	lockDir, _, err := r.lockSetup()
	if err != nil {
		return nil // no usable lock dir: nobody can hold a lock in it
	}
	fl, err := acquireFileLock(lockDir, j.Session)
	if errors.Is(err, ErrBusy) {
		return heldElsewhere(j.ID)
	}
	if err == nil {
		fl.release()
	}
	return nil
}

func heldElsewhere(jobID string) error {
	return fmt.Errorf("%w: %w: job %s is left alone", ErrBusy, supervisor.ErrHeldElsewhere, jobID)
}

// prepareKill does what comes before killing a job's processes: it refuses a
// session held elsewhere and kills untracked leftovers while holding their run
// copy.
func (r *Runtime) prepareKill(ctx context.Context, j *job.Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkSessionFree(j); err != nil {
		return err
	}
	_, _, err := r.killUntracked(ctx, j.ID, j.Account)
	return err
}

// KillLeftover implements supervisor.LeftoverKiller: it kills what an earlier
// daemon left in the cgroup of a job that is not running. A job without a cgroup
// gets none.
func (r *Runtime) KillLeftover(ctx context.Context, j *job.Job) (killed bool, err error) {
	if r.tracked(j.ID) || r.cfg.Cgroups == nil {
		return false, nil
	}
	cg, ok, err := r.cfg.Cgroups.Lookup(j.ID)
	if err != nil || !ok {
		return false, err
	}
	if populated, perr := cg.Populated(); perr == nil && !populated {
		return false, nil
	}
	if err := r.checkSessionFree(j); err != nil {
		return false, err
	}
	r.mu.Lock()
	if r.jobs[j.ID] == nil {
		r.jobs[j.ID] = &jobEntry{cg: cg} // no spec needed to kill it
	}
	r.mu.Unlock()
	killed, leaseErr, err := r.killUntracked(ctx, j.ID, j.Account)
	return killed, errors.Join(leaseErr, err)
}

// HoldReleases postpones every lease release until resume is called. Reconcile
// holds them for its whole pass: the last release of an account deletes its run
// copy, which must not happen while a job of that account that is not yet adopted
// or killed may still be using it.
func (r *Runtime) HoldReleases() (resume func()) {
	r.mu.Lock()
	r.holds++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			r.holds--
			var queued []heldRelease
			if r.holds == 0 {
				queued, r.held = r.held, nil
			}
			r.mu.Unlock()
			for _, h := range queued {
				r.releaseLease(h.jobID, h.l)
			}
		})
	}
}

// releaseLease calls l's release (which the caller has already removed from the
// map, so it runs at most once) and reports a failure. While releases are held it
// queues l instead.
func (r *Runtime) releaseLease(jobID string, l *lease) {
	r.mu.Lock()
	if r.holds > 0 {
		r.held = append(r.held, heldRelease{jobID, l})
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if err := l.release(); err != nil && r.cfg.OnReleaseError != nil {
		r.cfg.OnReleaseError(jobID, l.account, err)
	}
}

// maybeRelease releases job's lease when its process tree is gone: the agent has
// exited (own, when given, must still be the job's current process record) and
// its cgroup is empty. It does nothing while a launch is in progress.
func (r *Runtime) maybeRelease(jobID string, own *jobEntry) {
	r.mu.Lock()
	l, e := r.leases[jobID], r.jobs[jobID]
	skip := l == nil || l.launching || e.running() || (own != nil && e != own)
	var cg Cgroup
	if e != nil {
		cg = e.cg
	}
	r.mu.Unlock()
	if skip {
		return
	}
	// The cgroup is checked even when there is no record of it yet; when it cannot
	// be had, the lease is kept.
	if cg == nil {
		var err error
		if cg, err = r.group(jobID); err != nil {
			return
		}
	}
	if populated, err := cg.Populated(); err != nil || populated {
		return // processes still run: a later Alive/Stop/kill/Reap releases
	}
	r.mu.Lock()
	if e == nil {
		e = r.jobs[jobID] // the record group made
	}
	if r.leases[jobID] != l || l.launching || r.jobs[jobID] != e || e.running() {
		r.mu.Unlock()
		return
	}
	delete(r.leases, jobID)
	delete(r.killRetries, jobID) // the tree is gone: nothing left to kill
	r.mu.Unlock()
	r.releaseLease(jobID, l)
}

// Reap releases every lease whose job has no process left (the agent exited and
// its cgroup is empty), whatever state the supervisor thinks the job is in. The
// daemon calls it every tick: a job that became done or failed is not probed
// again, and a Stop that failed (a tool outlived the kill) must not pin the
// account's run copy until the daemon restarts.
func (r *Runtime) Reap() {
	r.mu.Lock()
	ids := make([]string, 0, len(r.leases))
	for id := range r.leases {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		r.maybeRelease(id, nil)
	}
	r.retryKills()
}

// retryKills kills again the cgroup of every job whose kill failed and whose
// processes still run, so a lease is released once they die (SWAPOS-75). Bounded:
// the wait between tries doubles up to reapKillGapMax and after ReapKillTries the
// reaper gives up. OnReapEvent hears of the first retry and of giving up only.
func (r *Runtime) retryKills() {
	now := r.cfg.Clock.Now()
	r.mu.Lock()
	var due []string
	for id, k := range r.killRetries {
		if !k.gaveUp && !now.Before(k.next) {
			due = append(due, id)
		}
	}
	r.mu.Unlock()
	for _, id := range due {
		r.retryKill(id, now)
	}
}

func (r *Runtime) retryKill(id string, now time.Time) {
	r.mu.Lock()
	k, l, e := r.killRetries[id], r.leases[id], r.jobs[id]
	if k == nil || k.gaveUp || r.starting[id] > 0 || (l != nil && l.launching) {
		r.mu.Unlock()
		return
	}
	k.tries++
	gap := r.cfg.ReapKillGap << min(k.tries, 16)
	k.next = now.Add(min(gap, reapKillGapMax))
	tries, exhausted := k.tries, k.tries > r.cfg.ReapKillTries
	if exhausted {
		k.gaveUp = true
	}
	account := ""
	if l != nil {
		account = l.account
	}
	var cg Cgroup
	if e != nil {
		cg = e.cg
	}
	r.mu.Unlock()

	event := func(detail string) {
		if r.cfg.OnReapEvent != nil {
			r.cfg.OnReapEvent(id, account, detail)
		}
	}
	if cg == nil {
		// Look the group up: creating one would resurrect the cgroup of a job
		// that is long finished.
		g, exists, err := r.cfg.Cgroups.Lookup(id)
		switch {
		case err != nil:
			if exhausted {
				event("giving up killing the job's leftover processes: " + err.Error())
			}
			return
		case !exists:
			r.mu.Lock()
			delete(r.killRetries, id) // no group, nothing left to kill
			r.mu.Unlock()
			return
		}
		cg = g
	}
	if populated, err := cg.Populated(); err == nil && !populated && !e.running() {
		r.mu.Lock()
		delete(r.killRetries, id) // they died; maybeRelease takes the lease on its own
		r.mu.Unlock()
		return
	}
	if exhausted {
		event(fmt.Sprintf("giving up after %d kill retries: processes of the job still run; "+
			"its account run copy is kept until they exit", tries-1))
		return
	}
	err := cg.Kill()
	if tries == 1 {
		detail := "a kill of the job's processes failed; retrying on later ticks"
		if err != nil {
			detail += ": " + err.Error()
		}
		event(detail)
	}
}

// forceRelease releases job's lease; the caller knows the tree is gone.
func (r *Runtime) forceRelease(jobID string) {
	r.mu.Lock()
	l := r.leases[jobID]
	if l != nil && !l.launching { // a launch in progress settles its own lease
		delete(r.leases, jobID)
	} else {
		l = nil
	}
	r.mu.Unlock()
	if l != nil {
		r.releaseLease(jobID, l)
	}
}

func (r *Runtime) unregister(session string) {
	r.mu.Lock()
	delete(r.sessions, session)
	r.mu.Unlock()
}

// argv builds the command line. Flags first, then "--", then the prompt: a
// positional prompt after --allowedTools is mis-read as a tool name, and a prompt
// starting with "-" would be read as a flag (ADR-0004 spike 2).
func (r *Runtime) argv(s RunSpec, prompt, session string, newSession bool) []string {
	a := []string{r.cfg.Binary, "-p"}
	if newSession {
		a = append(a, "--session-id", session)
	} else {
		a = append(a, "--resume", session)
	}
	if s.Model != "" {
		a = append(a, "--model", s.Model)
	}
	a = append(a, "--output-format", "stream-json", "--verbose")
	tools := slices.Clone(s.AllowedTools)
	for _, t := range r.cfg.PreApproved {
		if !slices.Contains(tools, t) {
			tools = append(tools, t)
		}
	}
	if len(tools) > 0 {
		a = append(a, "--allowedTools", strings.Join(tools, ","))
	}
	if s.Effort != "" {
		a = append(a, "--effort", s.Effort)
	}
	// --mcp-config takes several values: a flag or "--" must follow it.
	if r.cfg.MCPConfig != "" {
		a = append(a, "--mcp-config", r.cfg.MCPConfig)
	}
	if r.cfg.Settings != "" {
		a = append(a, "--settings", r.cfg.Settings)
	}
	return append(a, "--", prompt)
}

// JobIDEnv names the variable that tells hooks and `swapos` calls which job they
// run in. The daemon sets it; a job spec cannot.
const JobIDEnv = "SWAPOS_JOB_ID"

// envFor builds the agent environment. The values the daemon owns (the job id,
// CLAUDE_CONFIG_DIR and, with per-job dirs, HOME and SWAPOS_STATE_DIR, ADR-0014 §2)
// are removed from the base environment and the job spec first and appended last,
// so a job spec cannot override them. With a job user the base environment must
// be given: falling back to the daemon's own would leak it (fail closed).
func (r *Runtime) envFor(jobID string, s RunSpec, configDir, home, state string) ([]string, error) {
	base := r.cfg.BaseEnv
	if base == nil {
		if r.cfg.JobUser != nil {
			return nil, permanent(errors.New("claude: job_user is set but no base environment is configured"))
		}
		base = os.Environ()
	}
	owned := map[string]bool{JobIDEnv: true, "CLAUDE_CONFIG_DIR": true}
	if home != "" {
		owned["HOME"], owned["SWAPOS_STATE_DIR"] = true, true
	}
	// The daemon's own values (in the base environment) that a job spec must not
	// replace: where the hooks talk to, and the context-guard thresholds.
	daemonOnly := map[string]bool{
		"SWAPOS_SOCKET": true, "SWAPOS_STATE_DIR": true, "SWAPOS_CONTEXT_SOFT": true, "SWAPOS_CONTEXT_HARD": true,
	}
	env := make([]string, 0, len(base)+len(s.ExtraEnv)+4)
	for i, list := range [][]string{base, s.ExtraEnv} {
		for _, kv := range list {
			k, _, _ := strings.Cut(kv, "=")
			if owned[k] || (i == 1 && daemonOnly[k]) {
				continue
			}
			env = append(env, kv)
		}
	}
	env = append(env, JobIDEnv+"="+jobID)
	if home != "" {
		env = append(env, "HOME="+home, "SWAPOS_STATE_DIR="+state)
	}
	return append(env, "CLAUDE_CONFIG_DIR="+configDir), nil
}

func (r *Runtime) openLogs(jobID string) (stdout, stderr *os.File, err error) {
	dir := filepath.Join(r.cfg.Logs, jobID)
	// The stream contains account details (ADR-0004): owner-only.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	open := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if stdout, err = open("stdout.jsonl"); err != nil {
		return nil, nil, err
	}
	if stderr, err = open("stderr.log"); err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	return stdout, stderr, nil
}
