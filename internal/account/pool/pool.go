// Package pool wires the account policy engine (ADR-0005), the credential
// materializer (ADR-0004) and the usage poller (ADR-0012) into the
// claude.AccountPicker that swaposd's runtime uses for every job start and
// resume.
//
// The pool owns the run-time inputs of the pure engine in package account: the
// running count per account (from the job store), last use, limit hits,
// hysteresis memory, manual drains and expiry overrides. Everything is guarded
// by one mutex; all file and network I/O (Prepare, Sync, the state file) happens
// outside or at the edge of it.
package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

// EventSwitch is the job event kind recorded when a job runs on another
// account than before.
const EventSwitch = "account.switch"

// Errors of Pool calls. The API maps them to status codes.
var (
	ErrUnknownAccount = errors.New("pool: unknown account")
	ErrInvalid        = errors.New("pool: invalid input")
	// ErrNoUsage means the pool has no usage poller to refresh.
	ErrNoUsage = errors.New("pool: no usage poller")
)

const (
	// DefaultUnhealthyFor is how long an account whose credentials could not be
	// materialised is left out of the pick.
	DefaultUnhealthyFor = 5 * time.Minute
	maxPickTries        = 3
	// pendingTTL: a decision that the job never started on is dropped.
	pendingTTL = 10 * time.Minute
	// preferTTL: a manual preference that no pick ever used is dropped.
	preferTTL = 24 * time.Hour
	// maxLimitHorizon is the longest a limit event is trusted (ADR-0014 §5: the
	// same 7 days the probe caps transcript resets at; the poller's own clamp is 8).
	maxLimitHorizon = 7 * 24 * time.Hour
	// maxAltConfigs bounds the cached configs of manual strategy chains.
	maxAltConfigs = 32
	// pruneGrace: manual state of a job that is not in the job list is kept this
	// long, so a job submitted a moment ago is not forgotten.
	pruneGrace = time.Minute
	// MaxManualRefreshes is the number of manual usage refreshes per account in
	// a rolling hour.
	MaxManualRefreshes = 4
	refreshWindow      = time.Hour
)

// Materializer is what the pool needs from *creds.Materializer.
type Materializer interface {
	Prepare(ctx context.Context, account string) (string, error)
	Sync(ctx context.Context, account string) (bool, error)
	ConfigDir(account string) string
}

// Options configure New. Config, Materializer, Jobs and StateDir are required.
type Options struct {
	Config       *account.Config
	Materializer Materializer
	// Poller supplies usage. Nil means usage is always unknown (and Refresh
	// reports ErrNoUsage). New registers every configured account with it.
	Poller *usage.Poller
	Clock  clock.Clock
	// Jobs lists every job that is not finished. The pool counts those in
	// running, stalled or overrun as running sessions; the rest tells it which
	// jobs still exist, so manual state of finished jobs can be dropped.
	Jobs func(ctx context.Context) ([]*job.Job, error)
	// Spec returns the project directory and model of a job.
	Spec func(jobID string) (dir, model string, err error)
	// Event stores a job event (kind EventSwitch).
	Event func(ctx context.Context, jobID, kind, detail string)
	// StateDir holds accounts-state.json.
	StateDir string
	Logger   *slog.Logger
	// UnhealthyFor overrides DefaultUnhealthyFor.
	UnhealthyFor time.Duration

	// Refresher and TokenEndpoint switch on the token refresh of idle accounts
	// (ADR-0013, see refresh.go); both nil or either nil means off. Audit, when
	// set, receives every refresh outcome except "not_needed".
	Refresher     TokenRefresher
	TokenEndpoint creds.TokenEndpoint
	Audit         func(account, outcome, detail string)
}

type leftMem struct {
	at     map[string]time.Time
	pct    map[string]float64
	resets map[string]time.Time
}

type pref struct {
	account  string
	strategy string // comma separated chain; empty = the configured one
	at       time.Time
}

// pending is the latest decision for a job. It becomes effective (last use,
// hysteresis, switch event) when the job is seen running on that account,
// because Runtime.CanResume probes Pick without starting anything.
type pending struct {
	account  string
	from     string
	reason   string
	chain    []string
	at       time.Time
	usedPref bool
}

type waitInfo struct {
	until  time.Time
	reason string
}

// Pool implements claude.AccountPicker with the ADR-0005 policy.
type Pool struct {
	o   Options
	clk clock.Clock
	log *slog.Logger

	statePath string

	mu             sync.Mutex
	base           *account.Config
	cfg            *account.Config // base with the persisted expiry overrides
	persisted      map[string]accountState
	alt            map[string]*account.Config // strategy override -> config
	lastUsed       map[string]time.Time
	holds          map[string]*limitHold  // limit events from transcripts, by account
	limitSeen      map[string]time.Time   // when the last limit event was taken per account
	eventAt        map[string]time.Time   // timestamp of the last limit event taken per account
	altOrder       []string               // keys of alt, oldest first
	exited         map[string]time.Time   // job id -> start stamp of the run whose exit was synced
	refreshes      map[string][]time.Time // account -> manual refreshes in the last hour
	spawn          func(func())           // runs background work; tests make it synchronous
	unhealthyUntil map[string]time.Time
	left           map[string]*leftMem
	lastSwitch     map[string]time.Time // job id -> last switch
	prefer         map[string]pref
	pend           map[string]*pending
	wait           *waitInfo

	// Token refresh (ADR-0013). picking counts picks that decided on an account
	// and have not yet recorded their pending entry; refreshing marks accounts
	// whose token is being refreshed. Both are read and written under mu, so a
	// pick and a refresh of one account never overlap.
	picking     map[string]int
	refreshing  map[string]bool
	lastRefresh map[string]time.Time // last attempt that reached the endpoint (or found no token)
	tokenExp    map[string]time.Time // access token expiry as last seen in the source
	// dead holds fingerprints of refresh tokens that were sent and must never be
	// sent again by this process, whether or not the state file has the mark.
	dead map[string]bool
	// persistMarked: relogin_required was set because new tokens could not be
	// stored; it is cleared when they have been.
	persistMarked map[string]bool
	noRT          map[string]string // account -> credential marker of the last no_refresh_token notice
	matErr        map[string]string // account -> last config-dir materialize error (logged once)
}

var _ claude.AccountPicker = (*Pool)(nil)

var _ claude.LimitViewer = (*Pool)(nil)

// New builds a pool and loads <StateDir>/accounts-state.json over the config.
func New(o Options) (*Pool, error) {
	switch {
	case o.Config == nil:
		return nil, errors.New("pool: no account config")
	case o.Materializer == nil:
		return nil, errors.New("pool: no materializer")
	case o.Jobs == nil:
		return nil, errors.New("pool: no jobs source")
	case o.StateDir == "":
		return nil, errors.New("pool: no state dir")
	}
	p := &Pool{
		o: o, clk: o.Clock, log: o.Logger, base: o.Config,
		statePath:      filepath.Join(o.StateDir, StateFileName),
		alt:            map[string]*account.Config{},
		lastUsed:       map[string]time.Time{},
		holds:          map[string]*limitHold{},
		eventAt:        map[string]time.Time{},
		limitSeen:      map[string]time.Time{},
		exited:         map[string]time.Time{},
		refreshes:      map[string][]time.Time{},
		spawn:          func(f func()) { go f() },
		unhealthyUntil: map[string]time.Time{},
		left:           map[string]*leftMem{},
		lastSwitch:     map[string]time.Time{},
		prefer:         map[string]pref{},
		pend:           map[string]*pending{},
		picking:        map[string]int{},
		refreshing:     map[string]bool{},
		lastRefresh:    map[string]time.Time{},
		tokenExp:       map[string]time.Time{},
		dead:           map[string]bool{},
		persistMarked:  map[string]bool{},
		noRT:           map[string]string{},
		matErr:         map[string]string{},
	}
	if p.clk == nil {
		p.clk = clock.Real{}
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	if p.o.UnhealthyFor <= 0 {
		p.o.UnhealthyFor = DefaultUnhealthyFor
	}
	st, err := loadState(p.statePath)
	if err != nil {
		return nil, err
	}
	p.persisted = map[string]accountState{}
	for name, s := range st {
		if _, ok := o.Config.Account(name); !ok {
			p.log.Warn("accounts-state.json names an account that is not configured; ignored", "account", name)
			continue
		}
		p.persisted[name] = s
	}
	if p.cfg, err = p.deriveLocked(nil); err != nil {
		return nil, err
	}
	if o.Poller != nil {
		for _, a := range o.Config.Accounts {
			o.Poller.Add(a.Name)
		}
	}
	return p, nil
}

// deriveLocked builds a config from the base one with the persisted expiry
// overrides and then mut applied. account.Config has no setters (the engine is
// pure), so the derived copy goes through YAML and the normal validation.
func (p *Pool) deriveLocked(mut func(*account.Config)) (*account.Config, error) {
	c := *p.base
	c.Accounts = slices.Clone(p.base.Accounts)
	for i := range c.Accounts {
		if s, ok := p.persisted[c.Accounts[i].Name]; ok && s.ExpiresAt != "" {
			c.Accounts[i].ExpiresAt = s.ExpiresAt
		}
	}
	if mut != nil {
		mut(&c)
	}
	b, err := yaml.Marshal(&c)
	if err != nil {
		return nil, fmt.Errorf("pool: derive config: %w", err)
	}
	out, err := account.ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("pool: derive config: %w", err)
	}
	return out, nil
}

// ConfigDir implements claude.AccountPicker.
func (p *Pool) ConfigDir(name string) string { return p.o.Materializer.ConfigDir(name) }

// Pick implements claude.AccountPicker. It chooses with the ADR-0005 engine and
// makes sure the account's config dir is ready. ("", false) means wait: no
// eligible account, or none whose credentials could be prepared.
//
// Pick is also what Runtime.CanResume asks, so it only prepares and decides;
// last use, hysteresis and the switch event take effect in Started, when the job
// is seen running on the account.
func (p *Pool) Pick(ctx context.Context, j *job.Job) (string, bool) {
	jobs, err := p.o.Jobs(ctx)
	if err != nil {
		p.log.Error("account pick: cannot list jobs", "job", j.ID, "error", err)
		return "", false
	}
	var dir, model string
	if p.o.Spec != nil {
		if dir, model, err = p.o.Spec(j.ID); err != nil {
			p.log.Warn("account pick: no run spec", "job", j.ID, "error", err)
		}
	}
	for try := 0; try < maxPickTries; try++ {
		// decide marks the account as being picked (p.picking) when it chooses
		// one; every path below releases that mark.
		dec, usedPref := p.decide(j, jobs, dir, model)
		if dec.Wait {
			p.setWait(&waitInfo{until: dec.Until, reason: dec.Reason})
			p.log.Debug("account pick: wait", "job", j.ID, "reason", dec.Reason)
			return "", false
		}
		if _, err := p.o.Materializer.Prepare(ctx, dec.Account); err != nil {
			p.releasePick(dec.Account)
			p.markUnhealthy(dec.Account)
			p.log.Warn("account unavailable: cannot prepare its config dir", "account", dec.Account, "job", j.ID, "error", err)
			if ctx.Err() != nil {
				return "", false
			}
			continue
		}
		p.setWait(nil)
		p.mu.Lock()
		p.pend[j.ID] = &pending{account: dec.Account, from: j.Account, reason: dec.Reason, chain: dec.Chain,
			at: p.clk.Now(), usedPref: usedPref}
		p.releasePickLocked(dec.Account)
		p.mu.Unlock()
		return dec.Account, true
	}
	p.setWait(&waitInfo{reason: "no account could be prepared"})
	return "", false
}

func (p *Pool) setWait(w *waitInfo) {
	p.mu.Lock()
	p.wait = w
	p.mu.Unlock()
}

func (p *Pool) markUnhealthy(name string) {
	p.mu.Lock()
	p.unhealthyUntil[name] = p.clk.Now().Add(p.o.UnhealthyFor)
	p.mu.Unlock()
}

func (p *Pool) releasePick(name string) {
	p.mu.Lock()
	p.releasePickLocked(name)
	p.mu.Unlock()
}

func (p *Pool) releasePickLocked(name string) {
	if p.picking[name] <= 1 {
		delete(p.picking, name)
		return
	}
	p.picking[name]--
}

// decide runs the engine for one job. The second result reports that the
// decision honoured a manual preference. A chosen account is marked as being
// picked in the same critical section, so a token refresh (which needs the
// account idle) cannot start between the decision and the pending entry.
func (p *Pool) decide(j *job.Job, jobs []*job.Job, dir, model string) (account.Decision, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	dec, usedPref := p.decideLocked(j, jobs, dir, model)
	if !dec.Wait {
		p.picking[dec.Account]++
	}
	return dec, usedPref
}

func (p *Pool) decideLocked(j *job.Job, jobs []*job.Job, dir, model string) (account.Decision, bool) {
	now := p.clk.Now()
	p.pruneLocked(now, jobs)
	p.reconcileLocked(now)

	req := account.Request{Session: j.Session, Project: dir, Model: model, CurrentAccount: j.Account,
		LastSwitchAt: p.lastSwitch[j.ID]}
	if req.Session == "" {
		req.Session = j.ID
	}
	if j.Account != "" && p.holdUntilLocked(j.Account).After(now) && j.ResetAt.After(now) {
		req.Reason = account.TriggerLimitHit
	}
	cfg := p.cfg
	pf, hasPref := p.prefer[j.ID]
	if hasPref {
		if req.Reason == account.TriggerNone {
			req.Reason = account.TriggerManual
		}
		req.LastSwitchAt = time.Time{} // a manual switch is not held back by the cooldown
		if pf.strategy != "" {
			if c, err := p.altLocked(pf.strategy); err == nil {
				cfg = c
			} else {
				p.log.Warn("manual strategy ignored", "job", j.ID, "error", err)
			}
		}
	}
	table := p.tableLocked(cfg, now, jobs, j, p.reservedLocked(now, jobs, j))
	if hasPref && pf.account != "" {
		for _, l := range account.Explain(cfg, table, req, now) {
			if l.Account == pf.account && l.Eligible {
				return account.Decision{Account: pf.account, Chain: []string{"manual"},
					Reason: "manual: " + pf.account + " requested"}, true
			}
		}
		p.log.Info("preferred account is not eligible; using the policy", "job", j.ID, "account", pf.account)
	}
	return account.Pick(cfg, table, req, now), hasPref
}

// altLocked is the config with the strategy chain of a manual request. Configs
// are cached by the canonical chain ("reset-soonest:any,best"), at most
// maxAltConfigs of them, the oldest dropped first.
func (p *Pool) altLocked(strategy string) (*account.Config, error) {
	chain, err := parseChain(strategy)
	if err != nil {
		return nil, err
	}
	key := strings.Join(chain, ",")
	if c, ok := p.alt[key]; ok {
		return c, nil
	}
	c, err := p.deriveLocked(func(c *account.Config) { c.Policy.Strategy = chain })
	if err != nil {
		return nil, err
	}
	p.alt[key] = c
	p.altOrder = append(p.altOrder, key)
	for len(p.altOrder) > maxAltConfigs {
		delete(p.alt, p.altOrder[0])
		p.altOrder = p.altOrder[1:]
	}
	return c, nil
}

func parseChain(s string) ([]string, error) {
	var chain []string
	for _, part := range strings.Split(s, ",") {
		st, err := account.ParseStrategy(part)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		chain = append(chain, st.String())
	}
	return chain, nil
}

// pruneLocked drops what is old, and what belongs to jobs that are finished or
// gone: jobs is the list of non-terminal jobs. Entries younger than pruneGrace
// are kept so a job submitted a moment ago is not missed.
func (p *Pool) pruneLocked(now time.Time, jobs []*job.Job) {
	live := make(map[string]bool, len(jobs))
	for _, x := range jobs {
		live[x.ID] = true
	}
	for id, pd := range p.pend {
		if now.Sub(pd.at) > pendingTTL {
			delete(p.pend, id)
		}
	}
	for id, pf := range p.prefer {
		if now.Sub(pf.at) > preferTTL || (!live[id] && now.Sub(pf.at) > pruneGrace) {
			delete(p.prefer, id)
		}
	}
	for id, at := range p.lastSwitch {
		if !live[id] && now.Sub(at) > pruneGrace {
			delete(p.lastSwitch, id)
		}
	}
	for id := range p.exited {
		if !live[id] {
			delete(p.exited, id)
		}
	}
}

// reservedLocked counts, per account, the picks of other jobs that are younger
// than pendingTTL and not yet visible as running sessions in jobs. They hold a
// slot until the start shows up in the job store, so two jobs placed before
// either is saved as running cannot both take the last slot of an account.
func (p *Pool) reservedLocked(now time.Time, jobs []*job.Job, requester *job.Job) map[string]int {
	counted := map[string]string{} // running job id -> account
	for _, x := range jobs {
		if x.Account != "" && (x.State == job.Running || x.State == job.Stalled || x.State == job.Overrun) {
			counted[x.ID] = x.Account
		}
	}
	out := map[string]int{}
	for id, pd := range p.pend {
		if requester != nil && id == requester.ID {
			continue
		}
		if now.Sub(pd.at) >= pendingTTL || counted[id] == pd.account {
			continue
		}
		out[pd.account]++
	}
	return out
}

// tableLocked builds the engine's account table. requester (may be nil) is the
// job being placed; it is not counted as a running session of its own, except
// on its current account, where the engine subtracts it again. reserved adds
// picks that are not running yet (see reservedLocked).
func (p *Pool) tableLocked(cfg *account.Config, now time.Time, jobs []*job.Job, requester *job.Job, reserved map[string]int) map[string]account.State {
	running := map[string]int{}
	for _, x := range jobs {
		if requester != nil && x.ID == requester.ID {
			continue
		}
		if x.Account != "" && (x.State == job.Running || x.State == job.Stalled || x.State == job.Overrun) {
			running[x.Account]++
		}
	}
	for a, n := range reserved {
		running[a] += n
	}
	if requester != nil && requester.Account != "" {
		running[requester.Account]++
	}
	table := make(map[string]account.State, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		st := account.State{
			Running:    running[a.Name],
			LastUsedAt: p.lastUsed[a.Name],
			Drained:    p.persisted[a.Name].Drained,

			ReloginRequired: p.persisted[a.Name].Relogin != nil,
			Refreshing:      p.refreshing[a.Name],
		}
		if p.o.Poller != nil {
			st.Usage, _ = p.o.Poller.Get(a.Name)
		}
		for _, t := range []time.Time{p.holdUntilLocked(a.Name), p.unhealthyUntil[a.Name]} {
			if t.After(now) && t.After(st.LimitedUntil) {
				st.LimitedUntil = t
			}
		}
		if l := p.left[a.Name]; l != nil {
			st.LeftAt, st.LeftPct, st.LeftResetsAt = cloneMap(l.at), cloneMap(l.pct), cloneMap(l.resets)
		}
		table[a.Name] = st
	}
	return table
}

func cloneMap[V any](m map[string]V) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Started tells the pool that a process of j was started at startedAt (the
// supervisor observes every active job each tick). It counts only as the start
// of the latest pick when j runs on that pick's account and the process began
// after the pick (startedAt not before it): a CanResume probe, which also
// picks, and a process of an earlier run do not qualify. Then the pick takes
// effect: last use, hysteresis memory of the account it left, the cooldown
// clock, a manual preference is used up, and the account.switch job event.
func (p *Pool) Started(ctx context.Context, j *job.Job, startedAt time.Time) {
	p.mu.Lock()
	pd := p.pend[j.ID]
	if pd == nil {
		p.mu.Unlock()
		return
	}
	now := p.clk.Now()
	if j.Account != pd.account || startedAt.IsZero() || startedAt.Before(pd.at) {
		if now.Sub(pd.at) > pendingTTL {
			delete(p.pend, j.ID)
		}
		p.mu.Unlock()
		return
	}
	delete(p.pend, j.ID)
	p.lastUsed[pd.account] = now
	if pd.usedPref {
		delete(p.prefer, j.ID)
	}
	switched := pd.from != "" && pd.from != pd.account
	if switched {
		p.leaveLocked(pd.from, now)
		p.lastSwitch[j.ID] = now
	}
	p.mu.Unlock()

	if !switched {
		p.log.Debug("job started on account", "job", j.ID, "account", pd.account)
		return
	}
	detail := fmt.Sprintf("from=%s to=%s reason=%s chain=%s", pd.from, pd.account, oneLine(pd.reason), strings.Join(pd.chain, ","))
	p.log.Info("account switch", "job", j.ID, "from", pd.from, "to", pd.account, "reason", pd.reason)
	if p.o.Event != nil {
		p.o.Event(ctx, j.ID, EventSwitch, detail)
	}
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// leaveLocked remembers where an account stood when it was left (ADR-0005 §4
// hysteresis): per window with a known reading, the time, the used percentage
// and the reset time then.
func (p *Pool) leaveLocked(name string, now time.Time) {
	if p.o.Poller == nil {
		return
	}
	u, _ := p.o.Poller.Get(name)
	if u.FetchedAt.IsZero() || len(u.Windows) == 0 {
		return
	}
	l := p.left[name]
	if l == nil {
		l = &leftMem{at: map[string]time.Time{}, pct: map[string]float64{}, resets: map[string]time.Time{}}
		p.left[name] = l
	}
	for w, wu := range u.Windows {
		l.at[w], l.pct[w], l.resets[w] = now, wu.UsedPct, wu.ResetsAt
	}
}

// Exited syncs the account's config dir back to the credential source after a
// job process on it ended, so a token Claude Code refreshed survives. run
// identifies the process (its start stamp): the sync happens once per run, not
// on every tick that sees the dead process. Errors are logged (never file
// content).
func (p *Pool) Exited(ctx context.Context, j *job.Job, run time.Time) {
	if j.Account == "" {
		return
	}
	p.mu.Lock()
	if last, ok := p.exited[j.ID]; ok && last.Equal(run) {
		p.mu.Unlock()
		return
	}
	p.exited[j.ID] = run
	p.mu.Unlock()
	if _, err := p.o.Materializer.Sync(ctx, j.Account); err != nil {
		p.log.Warn("credential sync failed after job exit", "account", j.Account, "job", j.ID, "error", err)
	}
}

// Waiting reports why the latest pick found nothing, and until when when that
// is known. ok is false when the latest pick succeeded or none ran.
func (p *Pool) Waiting() (until time.Time, reason string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.wait == nil {
		return time.Time{}, "", false
	}
	return p.wait.until, p.wait.reason, true
}

// Prefer asks that the next start or resume of a job tries the given account
// first (ADR-0005 manual trigger), or, with an empty account, uses the
// strategy chain given (comma separated, e.g. "reset-soonest:weekly,best") for
// that one pick. It does not interrupt a running process; it applies when the
// job is next started or resumed (after a limit, a pause, a restart). A
// preference whose account is not eligible falls back to the policy and stays
// until a pick uses it. Both empty clears the preference.
func (p *Pool) Prefer(jobID, name, strategy string) error {
	if jobID == "" {
		return fmt.Errorf("%w: empty job id", ErrInvalid)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if name == "" && strategy == "" {
		delete(p.prefer, jobID)
		return nil
	}
	if name != "" {
		if _, ok := p.cfg.Account(name); !ok {
			return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
		}
	}
	if strategy != "" {
		if _, err := p.altLocked(strategy); err != nil {
			return err
		}
	}
	p.prefer[jobID] = pref{account: name, strategy: strategy, at: p.clk.Now()}
	return nil
}

// Drain keeps an account from taking new work (manual trigger). Running
// sessions finish; it persists across restarts.
func (p *Pool) Drain(name string) error {
	return p.setState(name, func(s *accountState) { s.Drained = true })
}

// Undrain reverses Drain.
func (p *Pool) Undrain(name string) error {
	return p.setState(name, func(s *accountState) { s.Drained = false })
}

// SetExpires overrides expires_at of an account; the zero time removes the
// override so accounts.yaml applies again. It persists across restarts.
func (p *Pool) SetExpires(name string, t time.Time) error {
	return p.setState(name, func(s *accountState) {
		if t.IsZero() {
			s.ExpiresAt = ""
		} else {
			s.ExpiresAt = t.UTC().Format(time.RFC3339)
		}
	})
}

func (p *Pool) setState(name string, mut func(*accountState)) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.cfg.Account(name); !ok {
		return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
	}
	next := cloneMap(p.persisted)
	s := next[name]
	mut(&s)
	if s.empty() {
		delete(next, name)
	} else {
		next[name] = s
	}
	old := p.persisted
	p.persisted = next
	cfg, err := p.deriveLocked(nil)
	if err == nil {
		err = saveState(p.statePath, next)
	}
	if err != nil {
		p.persisted = old
		return err
	}
	p.cfg = cfg
	p.alt, p.altOrder = map[string]*account.Config{}, nil
	return nil
}

// ParseExpires reads an expires_at value as accounts.yaml does: a date (start
// of that day in policy.timezone) or RFC 3339. "" and "none" give the zero time.
func (p *Pool) ParseExpires(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "none") {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	p.mu.Lock()
	tz := p.cfg.Policy.Timezone
	p.mu.Unlock()
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	t, err := time.ParseInLocation("2006-01-02", s, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: expires_at %q is neither YYYY-MM-DD nor RFC 3339", ErrInvalid, s)
	}
	return t, nil
}

// RefreshLimitError: an account was refreshed by hand too often.
type RefreshLimitError struct{ After time.Duration }

func (e *RefreshLimitError) Error() string {
	return fmt.Sprintf("manual usage refresh is limited to %d per hour per account; next allowed in %s",
		MaxManualRefreshes, e.After.Round(time.Second))
}

// Refresh polls the account's usage now. At most MaxManualRefreshes calls per
// account and rolling hour are accepted (a *RefreshLimitError beyond that); the
// poller's own spacing and blocks apply on top: its *usage.BlockedError and
// *usage.TooSoonError come back unchanged.
func (p *Pool) Refresh(ctx context.Context, name string) error {
	p.mu.Lock()
	if _, ok := p.cfg.Account(name); !ok {
		p.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrUnknownAccount, name)
	}
	if p.o.Poller == nil {
		p.mu.Unlock()
		return ErrNoUsage
	}
	now := p.clk.Now()
	recent := p.refreshes[name][:0:0]
	for _, t := range p.refreshes[name] {
		if now.Sub(t) < refreshWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= MaxManualRefreshes {
		p.refreshes[name] = recent
		p.mu.Unlock()
		return &RefreshLimitError{After: recent[0].Add(refreshWindow).Sub(now)}
	}
	p.refreshes[name] = append(recent, now)
	p.mu.Unlock()
	return p.o.Poller.Refresh(ctx, name)
}

// Window is one usage window of a Row.
type Window struct {
	UsedPct  float64
	ResetsAt time.Time
}

// PollStatus is the poller's view of an account (error classes only).
type PollStatus struct {
	LastError    string
	LastSuccess  time.Time
	NextPoll     time.Time
	BlockedUntil time.Time
}

// Row is one line of the account table.
type Row struct {
	Name        string
	Kind        string
	Priority    int
	HasPriority bool
	Tags        []string

	Windows     map[string]Window
	UsageSource string
	FetchedAt   time.Time
	Stale       bool
	Poll        PollStatus

	ExpiresAt time.Time
	Running   int
	Drained   bool
	// LimitedUntil is the end of a limit hit, zero if none.
	LimitedUntil time.Time
	// Unavailable: the account's credentials could not be prepared recently.
	Unavailable bool

	// Token state (ADR-0013). RefreshEnabled is the account's `refresh`
	// setting. Relogin: the refresh token is dead; ReloginAt is when that was
	// found. TokenExpiresAt is the access token's expiry as last seen in the
	// credential source (zero: not known yet, or no refresh pass runs).
	RefreshEnabled bool
	Relogin        bool
	ReloginAt      time.Time
	TokenExpiresAt time.Time
	Refreshing     bool

	Eligible bool
	// Reason is why the account is not eligible now (empty when it is).
	Reason string
}

// Table returns the account table, ordered by priority then name, with the
// eligibility of each account for an empty request (default project, no model).
func (p *Pool) Table(ctx context.Context) ([]Row, error) {
	jobs, err := p.o.Jobs(ctx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clk.Now()
	p.pruneLocked(now, jobs)
	p.reconcileLocked(now)
	cfg := p.cfg
	table := p.tableLocked(cfg, now, jobs, nil, nil)
	lines := account.Explain(cfg, table, account.Request{Session: "table"}, now)
	rows := make([]Row, 0, len(lines))
	for _, l := range lines {
		a, _ := cfg.Account(l.Account)
		st := table[l.Account]
		r := Row{
			Name: a.Name, Kind: a.Kind, Tags: slices.Clone(a.Tags),
			ExpiresAt: a.Expires(), Running: st.Running, Drained: st.Drained,
			Eligible: l.Eligible, Reason: strings.Join(l.Reasons, "; "),
		}
		if a.Priority != nil {
			r.Priority, r.HasPriority = *a.Priority, true
		}
		r.RefreshEnabled, r.Refreshing, r.TokenExpiresAt = a.RefreshEnabled(), p.refreshing[a.Name], p.tokenExp[a.Name]
		if rs := p.persisted[a.Name].Relogin; rs != nil {
			r.Relogin = true
			r.ReloginAt, _ = time.Parse(time.RFC3339, rs.At)
		}
		if t := p.holdUntilLocked(a.Name); t.After(now) {
			r.LimitedUntil = t
		}
		if t := p.unhealthyUntil[a.Name]; t.After(now) {
			r.Unavailable = true
			r.Reason = joinReason("credentials unavailable until "+t.UTC().Format(time.RFC3339), r.Reason)
		}
		if len(st.Usage.Windows) > 0 {
			r.Windows = make(map[string]Window, len(st.Usage.Windows))
			for w, wu := range st.Usage.Windows {
				r.Windows[w] = Window{UsedPct: wu.UsedPct, ResetsAt: wu.ResetsAt}
			}
			r.UsageSource, r.FetchedAt = st.Usage.Source, st.Usage.FetchedAt
		}
		if p.o.Poller != nil {
			_, ps := p.o.Poller.Get(a.Name)
			r.Stale = ps.Stale
			r.Poll = PollStatus{LastError: ps.LastError, LastSuccess: ps.LastSuccess, NextPoll: ps.NextPoll, BlockedUntil: ps.BlockedUntil}
			if r.FetchedAt.IsZero() {
				r.UsageSource = ps.Source
			}
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func joinReason(a, b string) string {
	if b == "" {
		return a
	}
	return a + "; " + b
}

// Dry evaluates the policy for a request without choosing a job's account: the
// decision the engine would make now, and the per-account lines.
func (p *Pool) Dry(ctx context.Context, project, model string, long bool) (account.Decision, []account.Line, error) {
	jobs, err := p.o.Jobs(ctx)
	if err != nil {
		return account.Decision{}, nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clk.Now()
	req := account.Request{Session: "dry-run", Project: project, Model: model, Long: long}
	p.reconcileLocked(now)
	table := p.tableLocked(p.cfg, now, jobs, nil, nil)
	return account.Pick(p.cfg, table, req, now), account.Explain(p.cfg, table, req, now), nil
}
