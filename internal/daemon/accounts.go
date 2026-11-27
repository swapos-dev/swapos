package daemon

import (
	"bytes"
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

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/account/pool"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/version"
)

const (
	// prepareTimeout bounds the one-time Prepare of an account at start.
	prepareTimeout = 30 * time.Second
	// maxLimitScan is how much of the end of a transcript is searched for the
	// limit entry of a job that just hit a limit.
	maxLimitScan = 256 << 10
	// limitStartSlack is how much earlier than the runtime's start stamp a limit
	// entry of the new process may be dated.
	limitStartSlack = 2 * time.Second
	// pollerStopTimeout is how long shutdown waits for the usage poller.
	pollerStopTimeout = 5 * time.Second
	// refreshStopTimeout is how long shutdown waits for a token refresh in flight.
	refreshStopTimeout = 55 * time.Second
)

// accountPool is the pool and what runs beside it.
type accountPool struct {
	pool   *pool.Pool
	mat    *creds.Materializer
	poller *usage.Poller
	// audit logs the operator calls on the account routes.
	audit *audit.AccountLog
	// pollerDone is closed when the poller's Run has returned; nil when no
	// usage source is configured (limit events still work).
	pollerDone chan struct{}
	// refreshDone is closed when the token refresh loop (ADR-0013) has returned.
	refreshDone chan struct{}
	// sweepDone is closed when the retry of a skipped leftover sweep has
	// returned; nil when nothing was skipped.
	sweepDone chan struct{}
}

// newAccountPool loads accounts.yaml and builds the pool with its credential
// materializer and usage poller. ctx bounds the poller's life.
func newAccountPool(ctx context.Context, cfg *Config, store *job.Store, log *slog.Logger) (*accountPool, error) {
	acfg, err := account.LoadConfig(cfg.AccountsFile)
	if err != nil {
		return nil, err
	}
	mat := &creds.Materializer{
		RunDir:       cfg.AccountsRunDir,
		Source:       &creds.FileSource{Dir: cfg.CredentialsDir},
		RequireTmpfs: cfg.RequireTmpfs,
	}
	// A run copy left by an earlier daemon (crash, kill, a release that failed) may
	// still belong to the job user, which the new daemon's Prepare would refuse as
	// insecure: adopt and remove such copies before the pool starts.
	skipped := sweepLeftoverRunCopies(ctx, mat, cfg, cfgJobUID(cfg), jobCgroupsPopulated, log)

	// The usage poller reads each token from the account's config dir and must
	// not create dirs itself, so every account is materialized here when its
	// config dir has no login yet (an existing but empty dir does not count),
	// and by the pool's refresh pass later on (a login that appears while the
	// daemon runs).
	for _, a := range acfg.Accounts {
		if _, err := mat.ReadConfigFile(a.Name, creds.CredentialsFile); err == nil {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
		_, err := mat.Prepare(pctx, a.Name)
		cancel()
		if err != nil {
			log.Warn("account has no config dir yet; usage stays unknown until its credentials are in place", "account", a.Name, "error", err)
		}
	}

	sources := usageSourcesTok(cfg, matToken(mat))
	poller := &usage.Poller{Sources: sources, Clock: clock.Real{}}

	// Operator calls on the account routes and token refresh outcomes are
	// logged; without that log the pool does not start (a drain, a limit
	// override or a relogin mark nobody can trace is not wanted).
	alog, err := audit.OpenAccounts(filepath.Join(cfg.StateDir, "audit"))
	if err != nil {
		return nil, fmt.Errorf("account audit log: %w", err)
	}
	p, err := pool.New(pool.Options{
		Config:       acfg,
		Materializer: mat,
		Poller:       poller,
		Clock:        clock.Real{},
		// Refreshing the tokens of idle accounts (ADR-0013); per account it can
		// be switched off with `refresh: false` in accounts.yaml.
		Refresher:     mat,
		TokenEndpoint: newTokenEndpoint(),
		Audit:         tokenAudit(alog, log),
		Jobs: func(ctx context.Context) ([]*job.Job, error) {
			return store.List(ctx, job.Queued, job.Running, job.Stalled, job.Overrun, job.SuspendedLimit, job.WaitingReset, job.Paused)
		},
		Spec: func(id string) (string, string, error) {
			rs, err := store.Spec(context.Background(), id)
			return rs.Dir, rs.Model, err
		},
		Event: func(ctx context.Context, id, kind, detail string) {
			e := job.Event{JobID: id, At: time.Now(), Kind: kind, Detail: detail}
			if err := store.AddEvents(ctx, e); err != nil {
				log.Error("store job event", "job", id, "kind", kind, "error", err)
			}
		},
		StateDir: cfg.StateDir,
		Logger:   log,
	})
	if err != nil {
		alog.Close()
		return nil, err
	}
	ap := &accountPool{pool: p, mat: mat, poller: poller, audit: alog, refreshDone: make(chan struct{})}
	go func() {
		defer close(ap.refreshDone)
		p.RunTokenRefresh(ctx)
	}()
	if len(skipped) > 0 {
		// A sweep that had to be skipped is retried on later ticks, not only at the
		// next start.
		ap.sweepDone = make(chan struct{})
		every := cfg.Tick
		if every <= 0 {
			every = 30 * time.Second
		}
		go func() {
			defer close(ap.sweepDone)
			retryLeftoverSweep(ctx, every, mat, cfg, cfgJobUID(cfg), jobCgroupsPopulated, log, skipped)
		}()
	}
	if len(sources) > 0 {
		ap.pollerDone = make(chan struct{})
		go func() {
			defer close(ap.pollerDone)
			if err := poller.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("usage poller stopped", "error", err)
			}
		}()
	} else {
		log.Warn("no usage source enabled: account usage comes from limit events only")
	}
	log.Info("account pool enabled", "accounts_file", cfg.AccountsFile, "accounts", len(acfg.Accounts),
		"pooling", acfg.Pool.Enabled, "usage_endpoint", cfg.Usage.Endpoint, "header_probe", cfg.Usage.HeaderProbe)
	return ap, nil
}

// newTokenEndpoint builds the OAuth token endpoint client; tests replace it so
// that no test can reach the real endpoint.
var newTokenEndpoint = func() creds.TokenEndpoint {
	return &creds.HTTPTokenEndpoint{UserAgent: "swapos/" + version.Version}
}

// tokenAudit writes the outcome of a token refresh (or of a relogin mark change)
// to the account audit log. Outcomes and times only, never a token.
func tokenAudit(alog *audit.AccountLog, log *slog.Logger) func(account, outcome, detail string) {
	return func(acct, outcome, detail string) {
		rec := audit.AccountRecord{
			Time: time.Now(), Route: "token-refresh", Account: acct, PeerUID: -1, PeerPID: -1,
			Result: "ok", Detail: strings.TrimSpace(outcome + " " + detail),
		}
		if strings.HasPrefix(outcome, "error") {
			rec.Result = "error"
		}
		if err := alog.AppendAccount(rec); err != nil {
			log.Error("account audit write failed", "route", rec.Route, "error", err)
		}
	}
}

// usageSources builds the sources the config enables, best first: the usage
// endpoint, then the opt-in header probe. Both read the token from the
// account's config dir at request time and never create it.
func usageSources(cfg *Config, configDir func(account string) string) []usage.Source {
	return usageSourcesTok(cfg, func(name string) (string, error) { return usage.TokenFromConfigDir(configDir(name)) })
}

// matToken reads an account's access token through the creds layer (os.Root
// handle chain, owner and hard-link checks, the account's lock), never by path:
// the run copy is job-owned while a job runs.
func matToken(mat *creds.Materializer) func(account string) (string, error) {
	return func(name string) (string, error) {
		b, err := mat.ReadConfigFile(name, creds.CredentialsFile)
		switch {
		case err == nil:
			return usage.TokenFromCredentials(b)
		case errors.Is(err, fs.ErrNotExist):
			return "", usage.ErrNoToken
		default:
			return "", usage.ErrBadCredentials // class only; never the path or content
		}
	}
}

func usageSourcesTok(cfg *Config, token func(account string) (string, error)) []usage.Source {
	ua := "swapos/" + version.Version
	var sources []usage.Source
	if cfg.Usage.Endpoint {
		sources = append(sources, &usage.EndpointSource{Token: token, UserAgent: ua})
	}
	if cfg.Usage.HeaderProbe {
		sources = append(sources, &usage.HeaderSource{Token: token, UserAgent: ua, Model: cfg.Usage.HeaderProbeModel})
	}
	return sources
}

// stop waits for the poller to return after ctx was cancelled.
func (a *accountPool) stop(log *slog.Logger) {
	if a == nil {
		return
	}
	defer a.audit.Close()
	if a.sweepDone != nil {
		select {
		case <-a.sweepDone:
		case <-time.After(pollerStopTimeout):
			log.Warn("leftover run copy sweep did not stop in time")
		}
	}
	if a.refreshDone != nil {
		// a refresh in flight is not aborted (its response would be lost)
		select {
		case <-a.refreshDone:
		case <-time.After(refreshStopTimeout):
			log.Warn("token refresh did not stop in time")
		}
	}
	if a.pollerDone == nil {
		return
	}
	select {
	case <-a.pollerDone:
	case <-time.After(pollerStopTimeout):
		log.Warn("usage poller did not stop in time")
	}
}

// limitEventOf returns the newest rate-limit event in the job's own main
// transcript that belongs to the job's current process: ParseLimitEvent on
// lines of rt.Transcript(j) only (never a sub-agent transcript or any other
// path), and not older than the process start, so an event of the account the
// session used before cannot be charged to the account it runs on now (ADR-0012).
func limitEventOf(rt *claude.Runtime, j *job.Job, now time.Time) (claude.LimitEvent, bool) {
	started := rt.StartedAt(j)
	if started.IsZero() {
		return claude.LimitEvent{}, false
	}
	path, err := rt.Transcript(j)
	if err != nil {
		return claude.LimitEvent{}, false
	}
	b, err := readTail(path, maxLimitScan)
	if err != nil {
		return claude.LimitEvent{}, false
	}
	lines := bytes.Split(b, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		ev, ok := claude.ParseLimitEvent(lines[i], now)
		if !ok {
			continue
		}
		// The runtime stamps the start after the process was spawned, so a fast
		// process can write its entry slightly before that stamp.
		if ev.At.Before(started.Add(-limitStartSlack)) {
			return claude.LimitEvent{}, false
		}
		return ev, true
	}
	return claude.LimitEvent{}, false
}

// readTail returns the last n bytes of a regular file (a partial first line
// included; it simply fails to parse).
//
// A job can replace its transcript with a FIFO or a symlink, so the path is
// Lstat'ed, opened with O_NOFOLLOW|O_NONBLOCK (a FIFO would block the daemon
// otherwise) and the open file is checked again.
func readTail(path string, n int64) ([]byte, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow|noBlock, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	off := max(fi.Size()-n, 0)
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf, nil
}
