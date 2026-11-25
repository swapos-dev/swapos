package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account/pool"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/ctxguard"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
	"github.com/swapos-dev/swapos/internal/version"
)

const (
	apiShutdownTimeout = 5 * time.Second
	noAccountWarnEvery = 10 * time.Minute
	maxLogTail         = 4 << 20 // bytes read from the end of a transcript for the logs route
)

// Run opens the store, reconciles, ticks the supervisor and serves the API until
// ctx is cancelled. Running jobs are NOT stopped on shutdown. The next start
// does not adopt their processes: Reconcile restarts every active job from its
// session (see docs/swaposd.md).
func Run(ctx context.Context, cfg *Config, log *slog.Logger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	settings, err := cfg.Settings()
	if err != nil {
		return err
	}
	if err := cfg.VerifyManaged(); err != nil {
		return err
	}
	poolMode, err := cfg.PoolMode()
	if err != nil {
		return err
	}
	auditDir := filepath.Join(cfg.StateDir, "audit")
	for _, d := range []string{cfg.StateDir, cfg.SessionStore, cfg.LogsDir, auditDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}
	store, err := job.Open(filepath.Join(cfg.StateDir, "jobs.db"))
	if err != nil {
		return fmt.Errorf("open job store: %w", err)
	}
	defer store.Close()

	// A broken audit log must not stop the daemon: without it /v1/audit answers
	// 501 and the hooks write their fallback file instead.
	var apiOpts []api.Option
	if alog, err := audit.Open(auditDir); err != nil {
		log.Error("audit log disabled", "error", err)
	} else {
		defer alog.Close()
		apiOpts = append(apiOpts, api.WithAudit(alog))
	}

	var cgroups claude.CgroupFactory = claude.NoopCgroups{}
	if root := cfg.ResolveCgroupRoot(); root != "" {
		cgroups = claude.ManagerCgroups{M: &cgroup.Manager{Root: root}}
		log.Info("cgroups enabled", "root", root)
	} else {
		log.Warn("cgroups disabled: restarts cannot kill orphaned tools")
	}
	// Account selection: the pool when accounts_file exists, else the one static
	// account of the config (unchanged behaviour).
	var (
		picker claude.AccountPicker = claude.StaticAccount{Name: cfg.Account.Name, Dir: cfg.Account.ConfigDir}
		ap     *accountPool
	)
	poolCtx, stopPool := context.WithCancel(ctx)
	defer stopPool()
	if poolMode {
		if ap, err = newAccountPool(poolCtx, cfg, store, log); err != nil {
			return err
		}
		picker = ap.pool
		apiOpts = append(apiOpts, api.WithAccounts(poolAPI{p: ap.pool, usageSources: ap.pollerDone != nil}),
			api.WithAccountAudit(ap.audit), api.WithLogger(log))
		defer ap.stop(log)
		defer stopPool()
	} else if cfg.Account.Name == "" {
		log.Warn("no account configured: queued jobs wait until one is set in the config")
	}

	rt := claude.NewRuntime(claude.RuntimeConfig{
		Binary: cfg.ClaudeBinary,
		Specs: func(id string) (claude.RunSpec, error) {
			rs, err := store.Spec(context.Background(), id)
			if err != nil {
				return claude.RunSpec{}, err
			}
			return toClaudeSpec(rs), nil
		},
		Accounts:    picker,
		Cgroups:     cgroups,
		Store:       cfg.SessionStore,
		Logs:        cfg.LogsDir,
		BaseEnv:     baseEnv(cfg),
		Settings:    settings,
		HandoffFile: func(session string) (string, error) { return ctxguard.HandoffPath(cfg.StateDir, session) },
	})
	probe := &exitProbe{
		Probe: claude.NewProbe(claude.ProbeConfig{
			Locate:      rt.Transcript,
			Alive:       func(j *job.Job) (bool, error) { return rt.Alive(j), nil },
			Stats:       rt.Stats,
			Windows:     cfg.ContextWindows,
			HandoffFile: func(session string) (string, error) { return ctxguard.HandoffPath(cfg.StateDir, session) },
			Clock:       clock.Real{},
		}),
		rt:  rt,
		log: log,
	}
	if ap != nil {
		probe.pool = ap.pool
	}
	sup := supervisor.New(cfg.supervisorConfig(), store, clock.Real{}, probe, rt, logNotifier{log})

	if err := sup.Reconcile(ctx); err != nil {
		log.Error("reconcile", "error", err)
	}

	ln, err := api.Listen(cfg.Socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Socket, err)
	}
	apiCtx, stopAPI := context.WithCancel(context.Background())
	apiDone := make(chan error, 1)
	go func() {
		apiDone <- api.Serve(apiCtx, ln, api.NewHandler(api.Combine(sup, store), transcriptTail(rt, store), version.Version, apiOpts...))
	}()
	log.Info("serving", "socket", cfg.Socket, "state_dir", cfg.StateDir, "tick", cfg.Tick.String())

	var waiting func() (time.Time, string, bool)
	if ap != nil {
		waiting = ap.pool.Waiting
	}
	runErr := tickLoop(ctx, sup, cfg.Tick, log, apiDone, waiting)

	log.Info("shutting down: running jobs are left running")
	stopAPI()
	select {
	case err := <-apiDone:
		if err != nil && runErr == nil {
			runErr = fmt.Errorf("api: %w", err)
		}
	case <-time.After(apiShutdownTimeout):
		log.Warn("api did not shut down in time")
		_ = ln.Close()
	}
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("remove socket", "error", err)
	}
	return runErr
}

// tickLoop ticks until ctx is done or the API server stops on its own.
func tickLoop(ctx context.Context, sup *supervisor.Supervisor, every time.Duration, log *slog.Logger, apiDone chan error, waiting func() (time.Time, string, bool)) error {
	t := time.NewTicker(every)
	defer t.Stop()
	w := &tickLogger{log: log, now: time.Now, waiting: waiting}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-apiDone:
			apiDone <- err // let the shutdown code read it too
			if err == nil {
				err = errors.New("api server stopped")
			}
			return fmt.Errorf("api: %w", err)
		case <-t.C:
			w.report(safeTick(ctx, sup, log))
		}
	}
}

// safeTick runs one Tick; a panic is logged and turned into an error.
func safeTick(ctx context.Context, sup *supervisor.Supervisor, log *slog.Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic in supervisor tick", "panic", fmt.Sprint(r))
			err = nil
		}
	}()
	return sup.Tick(ctx)
}

// tickLogger logs Tick errors: "no account" at most every noAccountWarnEvery,
// everything else every time. A cancelled tick during shutdown is not an error.
type tickLogger struct {
	log      *slog.Logger
	now      func() time.Time
	lastWarn time.Time
	// waiting (pool mode only) says when the pool expects an account to be free.
	waiting func() (until time.Time, reason string, ok bool)
}

func (w *tickLogger) report(err error) {
	for _, e := range leaves(err) {
		switch {
		case errors.Is(e, context.Canceled):
		case errors.Is(e, claude.ErrNoAccount):
			if now := w.now(); w.lastWarn.IsZero() || now.Sub(w.lastWarn) >= noAccountWarnEvery {
				w.lastWarn = now
				msg := "jobs are waiting: no account available"
				if w.waiting != nil {
					if until, _, ok := w.waiting(); ok && !until.IsZero() {
						msg += " until " + until.UTC().Format(time.RFC3339)
					}
				}
				w.log.Warn(msg)
			}
		default:
			w.log.Error("tick", "error", e)
		}
	}
}

// leaves flattens errors.Join trees.
func leaves(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, leaves(e)...)
		}
		return out
	}
	return []error{err}
}

func (c *Config) supervisorConfig() supervisor.Config {
	sc := supervisor.DefaultConfig()
	if c.StallAfter > 0 {
		sc.StallAfter = c.StallAfter
	}
	if c.ToolTimeout > 0 {
		sc.ToolTimeout = c.ToolTimeout
	}
	if c.MaxRuntime > 0 {
		sc.MaxRuntime = c.MaxRuntime
	}
	if c.ResetMargin > 0 {
		sc.ResetMargin = c.ResetMargin
	}
	if c.MaxReconcileRestarts > 0 {
		sc.MaxReconcileRestarts = c.MaxReconcileRestarts
	}
	if c.ContextSoft > 0 {
		sc.ContextSoft = c.ContextSoft
	}
	if c.ContextHard > 0 {
		sc.ContextHard = c.ContextHard
	}
	if c.HandoffGrace > 0 {
		sc.HandoffGrace = c.HandoffGrace
	}
	return sc
}

// baseEnv is the environment of every agent process: the daemon's own, plus the
// state dir and socket so the hooks and the agent's `swapos` calls talk to this
// daemon, plus the context thresholds when configured (the context-guard hook
// reads them from the environment).
func baseEnv(c *Config) []string {
	drop := map[string]bool{"SWAPOS_STATE_DIR": true, "SWAPOS_SOCKET": true}
	if c.ContextSoft > 0 {
		drop["SWAPOS_CONTEXT_SOFT"] = true
	}
	if c.ContextHard > 0 {
		drop["SWAPOS_CONTEXT_HARD"] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !drop[k] {
			env = append(env, kv)
		}
	}
	env = append(env, "SWAPOS_STATE_DIR="+c.StateDir, "SWAPOS_SOCKET="+c.Socket)
	if c.ContextSoft > 0 {
		env = append(env, fmt.Sprintf("SWAPOS_CONTEXT_SOFT=%g", c.ContextSoft))
	}
	if c.ContextHard > 0 {
		env = append(env, fmt.Sprintf("SWAPOS_CONTEXT_HARD=%g", c.ContextHard))
	}
	return env
}

func toClaudeSpec(rs job.RunSpec) claude.RunSpec {
	return claude.RunSpec{
		Dir: rs.Dir, Prompt: rs.Prompt, Model: rs.Model, Effort: rs.Effort,
		AllowedTools: rs.AllowedTools, ExtraEnv: rs.ExtraEnv,
		Limits: cgroup.Limits{CPU: rs.CPU, MemoryMax: rs.MemoryMax, SwapMax: rs.SwapMax, NoSwap: rs.NoSwap, PidsMax: rs.PidsMax},
	}
}

// exitProbe adds "the agent exited with status 0" to the claude probe's view
// and, in pool mode, feeds the account pool: a job seen running (switch
// bookkeeping), a limit hit (the account is limited until its reset) and an
// exited process (credentials are synced back).
type exitProbe struct {
	*claude.Probe
	rt   *claude.Runtime
	pool *pool.Pool // nil in static account mode
	log  *slog.Logger
}

func (p *exitProbe) Observe(ctx context.Context, j *job.Job) (supervisor.Observation, error) {
	obs, err := p.Probe.Observe(ctx, j)
	if err == nil && p.pool != nil {
		p.feedPool(ctx, j, obs)
	}
	if err == nil && !obs.ProcessAlive {
		if exited, exitErr := p.rt.Exit(j); exited && exitErr == nil {
			obs.ExitedOK = true
		}
	}
	return obs, err
}

// feedPool tells the account pool what this observation means for j.Account.
// A limit counts only as an event parsed from the job's own main transcript
// for the account it runs on (limitEventOf); the probe's observation alone never
// reaches the usage poller.
func (p *exitProbe) feedPool(ctx context.Context, j *job.Job, obs supervisor.Observation) {
	// A start counts when the runtime has a process stamp for the job (the pool
	// checks it is newer than its pick): a process that is alive, or one that
	// ran and ended between two ticks, as a quick job does.
	started := p.rt.StartedAt(j)
	if obs.ProcessAlive || !started.IsZero() {
		p.pool.Started(ctx, j, started)
	}
	if obs.LimitHit && j.Account != "" {
		if ev, ok := limitEventOf(p.rt, j, time.Now()); ok {
			if err := p.pool.Limited(j.Account, ev); err != nil {
				p.log.Warn("record account limit", "account", j.Account, "job", j.ID, "error", err)
			}
		} else {
			p.log.Debug("limit hit without a usable limit entry in the job's transcript", "account", j.Account, "job", j.ID)
		}
	}
	if !obs.ProcessAlive {
		p.pool.Exited(ctx, j, started) // once per process, not once per tick
	}
}

// logNotifier logs job events. The supervisor has already stored them on the
// parent's timeline. TODO(SWAPOS-24): deliver them to the parent session.
type logNotifier struct{ log *slog.Logger }

func (n logNotifier) Notify(_ context.Context, parentID string, e job.Event) error {
	n.log.Info("job event", "job", e.JobID, "parent", parentID, "kind", e.Kind, "detail", e.Detail)
	return nil
}

// transcriptTail returns the logs route source: the last lines of the job's
// transcript. A job without a transcript yet has empty logs.
func transcriptTail(rt *claude.Runtime, store *job.Store) api.LogsFunc {
	return func(ctx context.Context, id string, lines int) (string, error) {
		j, err := store.Get(ctx, id)
		if err != nil {
			return "", err
		}
		path, err := rt.Transcript(j)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		defer f.Close()
		return tailLines(f, lines)
	}
}

// tailLines returns the last n lines of f, reading at most maxLogTail bytes.
func tailLines(f *os.File, n int) (string, error) {
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	off := max(fi.Size()-maxLogTail, 0)
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	s := string(buf)
	if off > 0 { // started mid-line: drop the partial first line
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return "", nil
	}
	parts := strings.Split(s, "\n")
	if len(parts) > n {
		parts = parts[len(parts)-n:]
	}
	return strings.Join(parts, "\n") + "\n", nil
}
