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
	"github.com/swapos-dev/swapos/internal/ledger"
	"github.com/swapos-dev/swapos/internal/notify"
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
// adopts an agent that is still alive in its job cgroup and restarts every other
// active job from its session (Reconcile, see docs/swaposd.md).
func Run(ctx context.Context, cfg *Config, log *slog.Logger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	settings, err := cfg.Settings()
	if err != nil {
		return err
	}
	mcpConfig, err := cfg.MCPConfig()
	if err != nil {
		return err
	}
	if mcpConfig == "" && cfg.jobToolsOn() {
		log.Warn("managed MCP configuration found: Claude Code refuses --mcp-config beside it, so the job tools are off",
			"path", managedMCPFile)
	}
	if err := cfg.VerifyManaged(); err != nil {
		return err
	}
	poolMode, err := cfg.PoolMode()
	if err != nil {
		return err
	}
	// The config is sound. Before anything touches state, run copies or jobs: one
	// daemon per state_dir.
	unlock, err := lockInstance(cfg.StateDir)
	if err != nil {
		return err
	}
	defer unlock()
	iso, err := cfg.prepareJobIsolation()
	if err != nil {
		return err
	}
	if iso == nil {
		log.Warn(NoIsolationWarning, "uid", os.Geteuid())
	} else {
		log.Info("jobs run as the job user", "user", iso.User.Name, "uid", iso.User.UID, "gid", iso.User.GID,
			"home_root", cfg.JobHomeRoot, "state_root", cfg.JobStateDir)
		if iso.ClaudeMissing != "" {
			log.Warn("agent binary not found: every job is refused until it is installed and swaposd restarted", "error", iso.ClaudeMissing)
		}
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
	var (
		apiOpts   []api.Option
		auditSink func(audit.Record) error // nil when the audit log is off
	)
	if alog, err := audit.Open(auditDir); err != nil {
		log.Error("audit log disabled", "error", err)
	} else {
		defer alog.Close()
		apiOpts = append(apiOpts, api.WithAudit(alog))
		auditSink = alog.Append
	}

	var cgroups claude.CgroupFactory = claude.NoopCgroups{}
	if root := cfg.ResolveCgroupRoot(); root != "" {
		cgroups = claude.ManagerCgroups{M: &cgroup.Manager{Root: root}}
		log.Info("cgroups enabled", "root", root)
	} else if iso != nil {
		log.Error("job_user is set but cgroups are disabled: every job will be refused " +
			"(jobs run as the job user only inside their own cgroup; set cgroup_root or fix /sys/fs/cgroup/swapos)")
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

	rcfg := claude.RuntimeConfig{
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
		MCPConfig:   mcpConfig,
		HandoffFile: func(session string) (string, error) { return ctxguard.HandoffPath(cfg.StateDir, session) },
	}
	if mcpConfig != "" {
		rcfg.PreApproved = jobReadTools
	}
	rcfg.OnWorkdir = workdirHook(store, iso, log)
	rcfg.ResolvedDir = func(id string) (string, error) {
		w, err := store.Workdir(context.Background(), id)
		return w.Path, err
	}
	jobUID := -1 // jobs share the daemon's uid
	if iso != nil {
		jobUID = int(iso.User.UID)
	}
	if ap != nil {
		// Every launch holds the account's run copy (and, with a job user, hands it
		// to the job uid) until its process tree is gone; the last release syncs the
		// credentials back and deletes the copy.
		mat := ap.mat
		rcfg.Acquire = func(ctx context.Context, account string) (string, func() error, error) {
			return mat.Acquire(ctx, account, jobUID)
		}
		rcfg.OnReleaseError = func(id, account string, err error) {
			log.Error("release of the account run copy failed; the copy is kept", "job", id, "account", account, "error", err)
		}
		// Told when the reaper starts retrying a failed kill, and when it gives up:
		// once each, on the log and on the job's timeline.
		rcfg.OnReapEvent = func(id, account, detail string) {
			log.Warn("job processes could not be killed; the account run copy is held", "job", id, "account", account, "detail", detail)
			ev := job.Event{JobID: id, At: time.Now(), Kind: job.EvReapRetry, Detail: detail}
			if err := store.AddEvents(ctx, ev); err != nil {
				log.Warn("cannot record the reaper event", "job", id, "error", err)
			}
		}
		iw := &insecureWatcher{src: mat, log: log}
		insCtx, stopIns := context.WithCancel(ctx)
		defer stopIns()
		go iw.run(insCtx, cfg.Tick)
	}
	if iso != nil {
		if ap == nil && cfg.Account.Name != "" {
			return errors.New("config: job_user needs the account pool (accounts_file): a static `account:` " +
				"config dir cannot be handed to the job user safely")
		}
		locks := filepath.Join(cfg.StateDir, "locks")
		if err := ensureLockDir(cfg.StateDir, iso.User.UID, iso.User.GID); err != nil {
			return err
		}
		rcfg.JobUID, rcfg.LockDir = &jobUID, locks
		if ap != nil {
			rcfg.ConfigRoot = ap.mat.OpenConfigRoot
		}
		// With no account at all nothing can launch: queued jobs wait for an
		// account pool (a static account stays refused above).
		rcfg.Binary, rcfg.JobUser, rcfg.ExecHelper, rcfg.JobDirs = iso.Claude, iso.User, iso.Swapos, iso.Dirs
		checkDir := workdirChecker(iso.User.UID, log)
		rcfg.CheckWorkdir = checkDir
		apiOpts = append(apiOpts, api.WithSubmitValidator(func(_ context.Context, sp job.RunSpec) error {
			return checkDir(sp.Dir)
		}))
		imp, err := newFallbackImporter(cfg.JobStateDir, filepath.Join(cfg.StateDir, "audit-imported"), auditSink, log)
		if err != nil {
			return fmt.Errorf("audit import markers: %w", err)
		}
		sweepCtx, stopSweep := context.WithCancel(ctx)
		defer stopSweep()
		go jobDirSweeper(sweepCtx, cfg.Tick, iso.Dirs, store, imp, log)
	}
	// The task ledger (SWAPOS-23): built from the transcripts the probe reads, kept
	// in the root-owned state dir, used for resume prompts and `swapos job show`.
	lstore, err := ledger.NewStore(filepath.Join(cfg.StateDir, "ledger"))
	if err != nil {
		return err
	}
	lstore.OnError = func(id string, err error) { log.Warn("task ledger", "job", id, "error", err) }
	lstore.Finished = ledgerFinished(store) // at the file cap their ledgers make room
	// The notifier (SWAPOS-24): logs job events and wakes done parents.
	notifier := notify.NewWaker(wakerConfig(cfg, iso, store, log))
	rcfg.Continuation = func(id, reason string) string {
		if p := notifier.Prompt(id); p != "" {
			return p // the first run after a wake: tell the parent what happened
		}
		if l := lstore.Get(id); !l.Empty() {
			return ledger.Continuation(l, reason)
		}
		return ""
	}
	rcfg.LedgerBlock = func(id string) string { return ledger.Block(lstore.Get(id)) }
	apiOpts = append(apiOpts, api.WithLedger(func(id string) *ledger.Summary { return ledger.Summarize(lstore.Get(id)) }),
		api.WithNotifications(store.Notifications))
	rt := claude.NewRuntime(rcfg)
	if rcfg.Acquire != nil {
		// Give run copies back as soon as their job's tree is gone, independent of
		// what the supervisor still does with the job (finished jobs are not probed).
		reapCtx, stopReap := context.WithCancel(ctx)
		defer stopReap()
		go func() {
			t := time.NewTicker(cfg.Tick)
			defer t.Stop()
			for {
				select {
				case <-reapCtx.Done():
					return
				case <-t.C:
					rt.Reap()
				}
			}
		}()
	}
	probe := &exitProbe{
		Probe: claude.NewProbe(claude.ProbeConfig{
			Locate: rt.Transcript,
			Alive:  func(j *job.Job) (bool, error) { return rt.Alive(j), nil },
			Stats:  rt.Stats,
			// A resumed agent is not suspended for the limit entry of its last run.
			RunStartedAt: rt.RunStartedAt,
			Windows:      cfg.ContextWindows,
			StoreRoot:    cfg.SessionStore, // transcripts are opened below it, never by path
			OpenHandoff:  rt.OpenHandoff,   // per-job state dir with job_user, else <state_dir>/handoff
			Clock:        clock.Real{},
			Ledger:       lstore,
			// Told once per job and reason: the job's transcript went past a bound.
			OnDegraded: func(id, reason string) {
				log.Warn("transcript probe degraded for a job; the job is not failed", "job", id, "reason", reason)
			},

			WaitingOnChild: waitingOnChild(store, clock.Real{}, cfg.supervisorConfig().StallAfter, log),
		}),
		rt:  rt,
		log: log,
	}
	if ap != nil {
		probe.pool = ap.pool
	}
	// Finished jobs leave memory (probe.Forget drops their ledger too) and old
	// ledger files are pruned.
	houseCtx, stopHouse := context.WithCancel(ctx)
	defer stopHouse()
	go ledgerHousekeeper(houseCtx, cfg.Tick, lstore, store, cfg.ledgerRetention(), probe.Probe.Forget, log)
	sup := supervisor.New(cfg.supervisorConfig(), store, clock.Real{}, probe, rt, notifier)

	err = sup.Reconcile(ctx)
	if ctx.Err() != nil {
		log.Info("shutting down during reconcile: running jobs are left running")
		return nil
	}
	if err != nil {
		log.Error("reconcile", "error", err)
	}

	// The admin socket never serves the job user (ADR-0014 §6).
	var adminJobUID *uint32
	if iso != nil {
		adminJobUID = &iso.User.UID
	}
	ln, err := api.ListenWith(cfg.Socket, api.ListenOptions{Allow: api.AdminRule(adminJobUID)})
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Socket, err)
	}
	apiCtx, stopAPI := context.WithCancel(context.Background())
	apiDone := make(chan error, 2)
	go func() {
		apiDone <- api.Serve(apiCtx, ln, api.NewHandler(api.Combine(sup, store), transcriptTail(rt, store), version.Version, apiOpts...))
	}()
	log.Info("serving", "socket", cfg.Socket, "state_dir", cfg.StateDir, "tick", cfg.Tick.String())
	jsrv, err := startJobSocket(apiCtx, cfg, iso, cfg.ResolveCgroupRoot(),
		api.NewJobHandler(api.Combine(sup, store), version.Version,
			api.JobSocketConfig{Cgroups: cfg.ResolveCgroupRoot() != "", DefaultMaxRuntime: cfg.supervisorConfig().MaxRuntime,
				DefaultStallAfter: cfg.supervisorConfig().StallAfter}, apiOpts...), log)
	if err != nil {
		stopAPI()
		<-apiDone
		_ = os.Remove(cfg.Socket)
		return err
	}
	jobStopped := make(chan struct{})
	go func() {
		defer close(jobStopped)
		// The job server stopping on its own (not by shutdown) stops the daemon too.
		if err := <-jsrv.done; err != nil {
			apiDone <- fmt.Errorf("job socket: %w", err)
		}
	}()

	var waiting func() (time.Time, string, bool)
	if ap != nil {
		waiting = ap.pool.Waiting
	}
	wake := func(ctx context.Context) error { return notifier.Tick(ctx, sup) }
	runErr := tickLoop(ctx, sup, cfg.Tick, log, apiDone, waiting, wake)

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
	select {
	case <-jobStopped:
	case <-time.After(apiShutdownTimeout):
		log.Warn("job socket did not shut down in time")
		_ = jsrv.ln.Close()
	}
	jsrv.remove(log)
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("remove socket", "error", err)
	}
	return runErr
}

// tickLoop ticks until ctx is done or the API server stops on its own.
// The after functions run behind every tick, on the same goroutine.
func tickLoop(ctx context.Context, sup *supervisor.Supervisor, every time.Duration, log *slog.Logger, apiDone chan error,
	waiting func() (time.Time, string, bool), after ...func(context.Context) error) error {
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
			for _, f := range after {
				w.report(f(ctx))
			}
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

func toClaudeSpec(rs job.RunSpec) claude.RunSpec {
	return claude.RunSpec{
		Dir: rs.Dir, Prompt: rs.Prompt, Model: rs.Model, Effort: rs.Effort,
		// SWAPOS_SOCKET is the job socket, whatever the spec says (ADR-0014 §6).
		AllowedTools: rs.AllowedTools, ExtraEnv: stripJobSocketEnv(rs.ExtraEnv),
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

// wakerConfig is the notifier's configuration. With per-job directories (iso) a
// job is woken only after the sweep removed those of its last run: a wake never
// overlaps the removal, and the audit fallback was imported before it.
func wakerConfig(cfg *Config, iso *jobIsolation, store notify.Store, log *slog.Logger) notify.WakerConfig {
	wc := notify.WakerConfig{Store: store, Clock: clock.Real{},
		Debounce: cfg.Notify.WakeDebounce, MaxWakes: cfg.Notify.MaxWakes, Log: log}
	if iso != nil {
		wc.Ready = iso.Dirs.Gone
	}
	return wc
}

// transcriptTail returns the logs route source: the last lines of the job's
// transcript. A job without a transcript yet has empty logs.
func transcriptTail(rt *claude.Runtime, store *job.Store) api.LogsFunc {
	return func(ctx context.Context, id string, lines int) (string, error) {
		j, err := store.Get(ctx, id)
		if err != nil {
			return "", err
		}
		// The job can write the session store: never open the path directly.
		f, fi, err := rt.OpenTranscript(j)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		defer f.Close()
		return tailLines(f, fi.Size(), lines)
	}
}

// tailLines returns the last n lines of the first size bytes of f, reading at
// most maxLogTail bytes of them: a file that grows meanwhile adds nothing, and
// one that shrinks gives what is left.
func tailLines(f io.ReaderAt, size int64, n int) (string, error) {
	off := max(size-maxLogTail, 0)
	buf, err := io.ReadAll(io.NewSectionReader(f, off, size-off))
	if err != nil {
		return "", err
	}
	s := string(buf)
	if off > 0 { // started mid-line: drop the partial first line
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	s = strings.TrimSuffix(s, "\n")
	if s == "" || n <= 0 {
		return "", nil
	}
	// Walk back over at most n newlines: no slice of every line of the buffer.
	start := len(s)
	for ; n > 0 && start >= 0; n-- {
		start = strings.LastIndexByte(s[:start], '\n')
	}
	return s[start+1:] + "\n", nil
}
