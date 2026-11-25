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
	"os"
	"path/filepath"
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
	ErrNoAccount = errors.New("claude: no eligible account")
	// ErrNoSession means the job has no session to resume yet.
	ErrNoSession = errors.New("claude: job has no session yet")
	// ErrNotTracked means the runtime has no process record for the job.
	ErrNotTracked = errors.New("claude: job not tracked by this runtime")
)

// Prompts sent on resume and nudge.
const (
	ResumePrompt = "continue. Before you go on: your previous run was interrupted (limit, restart or crash). " +
		"If your last tool call shows '[Tool call interrupted…', check its effects before repeating it."
	NudgePrompt = "Report your status in 3 lines, then continue."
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
	// Interrupted lists sub-agents of the job that ended early, to re-launch.
	Interrupted func(jobID string) []string
	// HandoffFile returns where the agent was asked to write its handoff for a
	// session (ctxguard.HandoffPath; injected because ctxguard imports this
	// package). Nil means "no agent-written handoff": the fallback is used.
	HandoffFile func(session string) (string, error)
	// HandoffEnricher returns extra text (e.g. memory hits) to append to the
	// brief of a new session. Best effort: its error is ignored. Nil by default.
	// TODO(SWAPOS-40): wire the memory pre-fetch (ADR-0007 L2) here.
	HandoffEnricher func(ctx context.Context, j *job.Job, handoff string) (string, error)

	StopGrace   time.Duration // SIGTERM → cgroup kill; default 10s
	KillTimeout time.Duration // wait for an empty cgroup; default 30s
}

type jobEntry struct {
	cg      Cgroup
	proc    Process
	session string
	flock   *sessionLock
	started time.Time
	done    chan struct{} // closed when proc has exited
	exitErr error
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
}

var _ supervisor.Runtime = (*Runtime)(nil)

// NewRuntime returns a runtime. Missing optional fields get defaults.
func NewRuntime(cfg RuntimeConfig) *Runtime {
	if cfg.Binary == "" {
		cfg.Binary = "claude"
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Starter == nil {
		cfg.Starter = ExecStarter{}
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = 10 * time.Second
	}
	if cfg.KillTimeout == 0 {
		cfg.KillTimeout = 30 * time.Second
	}
	return &Runtime{cfg: cfg, jobs: map[string]*jobEntry{}, sessions: map[string]string{}}
}

// Start launches a new session (j.Session empty) or resumes j.Session.
func (r *Runtime) Start(ctx context.Context, j *job.Job) error {
	if j.Session == "" {
		return r.launch(ctx, j, "")
	}
	return r.launch(ctx, j, r.resumePrompt(j.ID))
}

// Nudge resumes the session asking for a status report. It never runs beside a
// live process: two `claude -p` on one session fork its history.
func (r *Runtime) Nudge(ctx context.Context, j *job.Job) error {
	if j.Session == "" {
		return ErrNoSession
	}
	return r.launch(ctx, j, NudgePrompt)
}

// Restart kills the job's cgroup, waits until it is empty and resumes.
func (r *Runtime) Restart(ctx context.Context, j *job.Job) error {
	if err := r.killAndWait(ctx, j.ID); err != nil {
		return err
	}
	return r.Start(ctx, j)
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
// removes it.
func (r *Runtime) Stop(ctx context.Context, j *job.Job) error {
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
	r.mu.Unlock()
	return nil
}

// CanResume reports whether an eligible account is free now.
func (r *Runtime) CanResume(ctx context.Context, j *job.Job) bool {
	_, ok := r.cfg.Accounts.Pick(ctx, j)
	return ok
}

// Alive reports whether the job has a running agent process or a populated cgroup.
func (r *Runtime) Alive(j *job.Job) bool {
	r.mu.Lock()
	e := r.jobs[j.ID]
	r.mu.Unlock()
	if e == nil {
		return false
	}
	if e.running() {
		return true
	}
	p, err := e.cg.Populated()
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

// StartedAt returns when the job's last process was started.
func (r *Runtime) StartedAt(j *job.Job) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.jobs[j.ID]; e != nil {
		return e.started
	}
	return time.Time{}
}

func (r *Runtime) resumePrompt(jobID string) string {
	p := ResumePrompt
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
func (r *Runtime) killAndWait(ctx context.Context, jobID string) error {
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
		select {
		case <-e.done:
		case <-wctx.Done():
			return fmt.Errorf("claude: process of %s not reaped: %w", jobID, wctx.Err())
		}
	}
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
	account, ok := c.Accounts.Pick(ctx, j)
	if !ok {
		return ErrNoAccount
	}
	configDir := c.Accounts.ConfigDir(account)
	if configDir == "" {
		return fmt.Errorf("claude: account %q has no config dir", account)
	}

	session := j.Session
	newSession := session == ""
	if newSession {
		if session, err = newUUID(); err != nil {
			return err
		}
		if !freshPrompt {
			prompt = spec.Prompt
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
	r.mu.Unlock()
	owner, lockDir := noOwner, c.LockDir
	if c.JobUID != nil {
		owner = *c.JobUID
		if lockDir == "" {
			r.unregister(session)
			return errors.New("claude: JobUID needs a root-only LockDir outside the session store")
		}
		if c.ConfigRoot == nil {
			r.unregister(session)
			return errors.New("claude: JobUID needs ConfigRoot (creds.Materializer.OpenConfigRoot)")
		}
	}
	if lockDir == "" {
		lockDir = filepath.Join(c.Store, "locks")
	} else if err := checkLockDir(lockDir, c.Store); err != nil {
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

	if err := r.links(account, configDir, spec.Dir, session, owner); err != nil {
		return err
	}
	cg, err := r.group(j.ID)
	if err != nil {
		return err
	}
	stdout, stderr, err := r.openLogs(j.ID)
	if err != nil {
		return err
	}
	defer stdout.Close()
	defer stderr.Close()
	dir, err := cg.OpenDir()
	if err != nil {
		return fmt.Errorf("claude: open cgroup: %w", err)
	}
	if dir != nil {
		defer dir.Close()
	}

	p, err := c.Starter.Start(ProcSpec{
		Args:      r.argv(spec, prompt, session, newSession),
		Dir:       spec.Dir,
		Env:       r.env(spec, configDir),
		Stdout:    stdout,
		Stderr:    stderr,
		CgroupDir: dir,
	})
	if err != nil {
		return fmt.Errorf("claude: start: %w", err)
	}
	if dir != nil && !p.InCgroup() {
		if err := cg.AddProc(p.PID()); err != nil {
			_ = p.Signal(sigkill)
			_ = p.Wait()
			return fmt.Errorf("claude: move pid %d into cgroup: %w", p.PID(), err)
		}
	}

	e := &jobEntry{cg: cg, proc: p, session: session, flock: fl, started: c.Clock.Now(), done: make(chan struct{})}
	r.mu.Lock()
	r.jobs[j.ID] = e
	r.mu.Unlock()
	started = true
	j.Session, j.Account = session, account
	go func() {
		e.exitErr = p.Wait()
		fl.release()
		r.unregister(session)
		close(e.done)
	}()
	return nil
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
	if len(s.AllowedTools) > 0 {
		a = append(a, "--allowedTools", strings.Join(s.AllowedTools, ","))
	}
	if s.Effort != "" {
		a = append(a, "--effort", s.Effort)
	}
	if r.cfg.Settings != "" {
		a = append(a, "--settings", r.cfg.Settings)
	}
	return append(a, "--", prompt)
}

func (r *Runtime) env(s RunSpec, configDir string) []string {
	base := r.cfg.BaseEnv
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, 0, len(base)+len(s.ExtraEnv)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			env = append(env, kv)
		}
	}
	env = append(env, s.ExtraEnv...)
	return append(env, "CLAUDE_CONFIG_DIR="+configDir)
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
