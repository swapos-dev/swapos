package usage

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
)

// Defaults of ADR-0012.
const (
	DefaultInterval   = 180 * time.Second
	DefaultJitter     = 0.1
	DefaultStaleAfter = 15 * time.Minute
	DefaultMinSpacing = 30 * time.Second

	backoffStart    = 30 * time.Second
	backoffMax      = 10 * time.Minute
	rateLimitMargin = 15 * time.Minute
	maxIdleWait     = time.Minute
	minIdleWait     = time.Second
)

// pollSlack is added to Poller.Timeout for the hard per-source deadline.
// A variable only so tests can shorten it.
var pollSlack = 2 * time.Second

// Errors of Poller calls (as opposed to errors of a source).
var (
	ErrUnknownAccount = errors.New("usage: account not registered")
	ErrBusy           = errors.New("usage: a poll is already in flight")
	ErrNoSources      = errors.New("usage: poller has no sources")
	// ErrBlocked: every source is in backoff or under a 429 block.
	ErrBlocked = errors.New("usage: polling blocked")
	// ErrTooSoon: a manual refresh came within MinSpacing of the last attempt.
	ErrTooSoon = errors.New("usage: refresh too soon")
)

// BlockedError is ErrBlocked with the time polling may resume.
type BlockedError struct{ Until time.Time }

func (e *BlockedError) Error() string {
	return "usage: polling blocked until " + e.Until.UTC().Format(time.RFC3339)
}
func (e *BlockedError) Is(target error) bool { return target == ErrBlocked }

// TooSoonError is ErrTooSoon with the earliest time a refresh is accepted.
type TooSoonError struct{ Until time.Time }

func (e *TooSoonError) Error() string {
	return "usage: refresh too soon, next allowed " + e.Until.UTC().Format(time.RFC3339)
}
func (e *TooSoonError) Is(target error) bool { return target == ErrTooSoon }

// Status is the poll state of one account. It holds error classes only, never
// text from a server.
type Status struct {
	Source       string    // source of the last good reading ("" = none yet)
	LastError    string    // class of the last failure of the latest poll ("" = none)
	LastAttempt  time.Time // start of the latest poll
	LastSuccess  time.Time // end of the latest good poll
	NextPoll     time.Time // when the schedule polls next
	BlockedUntil time.Time // zero unless no source may be polled now; then the earliest retry
	Stale        bool      // a reading exists but is older than StaleAfter
	InFlight     bool
}

// Poller keeps a current account.Usage per registered account. The zero values
// of the optional fields select the defaults above; a negative Jitter turns
// jitter off.
type Poller struct {
	Sources    []Source // by priority; the first one that answers wins
	Clock      clock.Clock
	Interval   time.Duration
	Jitter     float64 // fraction of Interval, applied as +-Jitter
	StaleAfter time.Duration
	MinSpacing time.Duration // minimum spacing of a manual Refresh after any attempt
	// Timeout is the per-request budget of the sources (default 5 s); every
	// source call is cut off after Timeout + 2 s whatever it does.
	Timeout  time.Duration
	OnUpdate func(account string, u account.Usage)

	// Rand returns a number in [0,1) for the jitter; default math/rand/v2.
	Rand func() float64
	// Sleep waits d in Run; default a real timer. It must return early with
	// nil when the Poller's schedule may have changed (see wake) and with an
	// error when ctx is done. Tests replace it to drive Run with a fake clock.
	Sleep func(ctx context.Context, d time.Duration) error

	once  sync.Once
	mu    sync.Mutex
	accts map[string]*acct
	wake  chan struct{}
}

type srcState struct {
	failures int
	retryAt  time.Time // earliest next request to this source (backoff or 429 block)
}

type acct struct {
	base   account.Usage
	events map[string]account.WindowUsage // limit-event windows still in force

	srcs        []srcState
	lastSource  string
	lastErr     string
	lastAttempt time.Time
	lastSuccess time.Time
	next        time.Time
	inflight    bool
}

func (p *Poller) init() {
	p.once.Do(func() {
		if p.Clock == nil {
			p.Clock = clock.Real{}
		}
		if p.Interval <= 0 {
			p.Interval = DefaultInterval
		}
		if p.Jitter == 0 {
			p.Jitter = DefaultJitter
		}
		if p.Jitter < 0 {
			p.Jitter = 0
		}
		if p.StaleAfter <= 0 {
			p.StaleAfter = DefaultStaleAfter
		}
		if p.MinSpacing <= 0 {
			p.MinSpacing = DefaultMinSpacing
		}
		if p.Timeout <= 0 {
			p.Timeout = defaultTimeout
		}
		if p.Rand == nil {
			p.Rand = rand.Float64
		}
		if p.Sleep == nil {
			p.Sleep = p.sleepReal
		}
		p.accts = map[string]*acct{}
		p.wake = make(chan struct{}, 1)
	})
}

func (p *Poller) kick() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Poller) sleepReal(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.wake:
		return nil
	case <-t.C:
		return nil
	}
}

// Add registers an account; its first poll is due at once. Adding a registered
// account changes nothing.
func (p *Poller) Add(name string) {
	p.init()
	p.mu.Lock()
	if _, ok := p.accts[name]; !ok {
		p.accts[name] = &acct{
			srcs:   make([]srcState, len(p.Sources)),
			next:   p.Clock.Now(),
			events: map[string]account.WindowUsage{},
		}
	}
	p.mu.Unlock()
	p.kick()
}

// Remove forgets an account. A poll in flight for it is discarded.
func (p *Poller) Remove(name string) {
	p.init()
	p.mu.Lock()
	delete(p.accts, name)
	p.mu.Unlock()
}

// Get returns the current usage of an account and its poll status. The usage
// is the zero Usage (unknown) when there is no reading or it is older than
// StaleAfter; windows whose ResetsAt has passed read 0 % with a zero ResetsAt.
// Limit events still in force are included at 100 %; while one is, FetchedAt is
// now, because the event holds until its reset and not for StaleAfter.
func (p *Poller) Get(name string) (account.Usage, Status) {
	p.init()
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accts[name]
	if a == nil {
		return account.Usage{}, Status{}
	}
	now := p.Clock.Now()
	return p.effective(a, now), p.status(a, now)
}

// baseUsage is the last poll reading without limit events: zero when there is
// none or it is older than StaleAfter; elapsed windows read 0 % with no reset.
// The caller holds p.mu.
func (p *Poller) baseUsage(a *acct, now time.Time) account.Usage {
	var out account.Usage
	if !a.base.FetchedAt.IsZero() && now.Sub(a.base.FetchedAt) <= p.StaleAfter {
		out = account.Usage{Windows: make(map[string]account.WindowUsage, len(a.base.Windows)), FetchedAt: a.base.FetchedAt, Source: a.base.Source}
		for k, w := range a.base.Windows {
			if !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
				w = account.WindowUsage{}
			}
			out.Windows[k] = w
		}
	}
	return out
}

// Base returns the last reading of a source (endpoint or header probe) without
// any limit event: what the account's own usage says, which a job cannot write
// to. The zero Usage means no reading or a stale one.
func (p *Poller) Base(name string) account.Usage {
	p.init()
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accts[name]
	if a == nil {
		return account.Usage{}
	}
	return p.baseUsage(a, p.Clock.Now())
}

// HasSources reports whether the poller has a source to read usage from.
func (p *Poller) HasSources() bool { return len(p.Sources) > 0 }

// ClearLimit drops the limit events of an account for the given windows, or all
// of them when none is given, and returns the windows it dropped.
func (p *Poller) ClearLimit(name string, windows ...string) []string {
	p.init()
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accts[name]
	if a == nil {
		return nil
	}
	if len(windows) == 0 {
		for k := range a.events {
			windows = append(windows, k)
		}
	}
	var dropped []string
	for _, w := range windows {
		if _, ok := a.events[w]; ok {
			delete(a.events, w)
			dropped = append(dropped, w)
		}
	}
	return dropped
}

// effective computes the visible usage; the caller holds p.mu.
func (p *Poller) effective(a *acct, now time.Time) account.Usage {
	out := p.baseUsage(a, now)
	evActive := false
	for k, w := range a.events {
		if !now.Before(w.ResetsAt) {
			delete(a.events, k)
			continue
		}
		if out.Windows == nil {
			out.Windows = map[string]account.WindowUsage{}
		}
		out.Windows[k] = w
		evActive = true
	}
	if evActive {
		out.FetchedAt = now
		out.Source = SourceLimitEvent
	}
	return out
}

func (p *Poller) status(a *acct, now time.Time) Status {
	st := Status{
		Source:      a.lastSource,
		LastError:   a.lastErr,
		LastAttempt: a.lastAttempt,
		LastSuccess: a.lastSuccess,
		NextPoll:    a.next,
		InFlight:    a.inflight,
		Stale:       !a.base.FetchedAt.IsZero() && now.Sub(a.base.FetchedAt) > p.StaleAfter,
	}
	if _, until, ok := a.eligible(now); !ok {
		st.BlockedUntil = until
	}
	return st
}

// eligible lists the sources that may be asked now. When there are none, ok is
// false and until is the earliest time one may be.
func (a *acct) eligible(now time.Time) (idx []int, until time.Time, ok bool) {
	for i, s := range a.srcs {
		if !now.Before(s.retryAt) {
			idx = append(idx, i)
		} else if until.IsZero() || s.retryAt.Before(until) {
			until = s.retryAt
		}
	}
	return idx, until, len(idx) > 0
}

// Refresh polls an account now. It obeys MinSpacing since the last attempt
// and any backoff or 429 block, and never runs two polls for one account. A
// nil result means a good reading was stored.
func (p *Poller) Refresh(ctx context.Context, name string) error {
	return p.poll(ctx, name, true)
}

// Limit applies a limit event from a transcript to an account at once and
// calls OnUpdate. Events already past their reset change nothing, and a reset
// further than 8 days out is clamped to 8 days. The caller (swaposd) must pass
// only events parsed from the transcript of a job that ran on this account.
func (p *Poller) Limit(name string, ev claude.LimitEvent) error {
	p.init()
	p.mu.Lock()
	a := p.accts[name]
	if a == nil {
		p.mu.Unlock()
		return ErrUnknownAccount
	}
	now := p.Clock.Now()
	lu := ApplyLimit(account.Usage{}, ev, now)
	if len(lu.Windows) == 0 {
		p.mu.Unlock()
		return nil
	}
	for k, w := range lu.Windows {
		a.events[k] = w
	}
	cur := p.effective(a, now)
	p.mu.Unlock()
	p.notify(name, cur)
	return nil
}

func (p *Poller) notify(name string, u account.Usage) {
	if p.OnUpdate != nil {
		p.OnUpdate(name, u)
	}
}

// Tick polls every account whose schedule is due, in parallel, and returns
// when they are done. Run calls it in a loop; tests call it directly.
func (p *Poller) Tick(ctx context.Context) {
	p.init()
	p.mu.Lock()
	now := p.Clock.Now()
	var due []string
	for n, a := range p.accts {
		if !a.inflight && !now.Before(a.next) {
			due = append(due, n)
		}
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.poll(ctx, n, false)
		}()
	}
	wg.Wait()
}

// Run polls on schedule until ctx is done and returns ctx's error.
func (p *Poller) Run(ctx context.Context) error {
	p.init()
	if len(p.Sources) == 0 {
		return ErrNoSources
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.Tick(ctx)
		if err := p.Sleep(ctx, p.untilNext()); err != nil {
			return err
		}
	}
}

// untilNext is how long Run may sleep: until the earliest schedule, within
// [1 s, 1 min] so a changed clock or a new account is noticed soon.
func (p *Poller) untilNext() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.Clock.Now()
	d := maxIdleWait
	for _, a := range p.accts {
		if w := a.next.Sub(now); w < d {
			d = w
		}
	}
	return max(d, minIdleWait)
}

// read calls one source under its own deadline (Timeout + 2 s). The call runs
// in its own goroutine, so a source or token function that ignores ctx (a hung
// read) cannot keep the poll, and with it inflight and Tick, waiting: poll gives
// up at the deadline and the late result is dropped.
func (p *Poller) read(ctx context.Context, s Source, name string) (account.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout+pollSlack)
	defer cancel()
	type res struct {
		u   account.Usage
		err error
	}
	ch := make(chan res, 1)
	go func() {
		u, err := s.Read(ctx, name)
		ch <- res{u, err}
	}()
	select {
	case r := <-ch:
		return r.u, r.err
	case <-ctx.Done():
		return account.Usage{}, fmt.Errorf("%w: %w", ErrTransport, ctx.Err())
	}
}

type outcome struct {
	i   int
	err error
}

func (p *Poller) poll(ctx context.Context, name string, manual bool) error {
	p.init()
	if len(p.Sources) == 0 {
		return ErrNoSources
	}
	p.mu.Lock()
	a := p.accts[name]
	if a == nil {
		p.mu.Unlock()
		return ErrUnknownAccount
	}
	if a.inflight {
		p.mu.Unlock()
		return ErrBusy
	}
	now := p.Clock.Now()
	elig, until, ok := a.eligible(now)
	if !ok {
		a.next = until
		p.mu.Unlock()
		return &BlockedError{Until: until}
	}
	if manual && !a.lastAttempt.IsZero() && now.Sub(a.lastAttempt) < p.MinSpacing {
		e := &TooSoonError{Until: a.lastAttempt.Add(p.MinSpacing)}
		p.mu.Unlock()
		return e
	}
	a.inflight = true
	a.lastAttempt = now
	p.mu.Unlock()

	var (
		got      account.Usage
		gotFrom  string
		gotOK    bool
		lastErr  error
		outcomes []outcome
	)
	for _, i := range elig {
		u, err := p.read(ctx, p.Sources[i], name)
		var rl *RateLimitedError
		reading := len(u.Windows) > 0 && (err == nil || errors.As(err, &rl))
		if err == nil && !reading {
			err = ErrBadResponse
		}
		outcomes = append(outcomes, outcome{i, err})
		if reading {
			got, gotFrom, gotOK = u, p.Sources[i].Name(), true
			break
		}
		lastErr = err
	}

	p.mu.Lock()
	a.inflight = false
	if p.accts[name] != a { // removed while polling
		p.mu.Unlock()
		return ErrUnknownAccount
	}
	now = p.Clock.Now()
	a.lastErr = ""
	for _, o := range outcomes {
		s := &a.srcs[o.i]
		if o.err == nil {
			*s = srcState{}
			continue
		}
		a.lastErr = ErrorClass(o.err)
		var rl *RateLimitedError
		if errors.As(o.err, &rl) { // also for a 429 that carried a reading
			s.retryAt = now.Add(rl.RetryAfter + rateLimitMargin)
			continue
		}
		s.failures++
		s.retryAt = now.Add(backoff(s.failures))
	}
	var cur account.Usage
	if gotOK {
		if got.FetchedAt.IsZero() {
			got.FetchedAt = now
		}
		a.base = got
		for k := range got.Windows {
			delete(a.events, k) // a newer reading replaces an older event
		}
		a.lastSource = gotFrom
		a.lastSuccess = now
		a.next = now.Add(p.jittered())
		cur = p.effective(a, now)
	} else {
		a.next = now.Add(backoffMax)
		for i, s := range a.srcs {
			if i == 0 || s.retryAt.Before(a.next) {
				a.next = s.retryAt
			}
		}
	}
	p.mu.Unlock()
	if gotOK {
		p.notify(name, cur)
		return nil
	}
	return lastErr
}

// backoff is 30 s doubling to 10 min for the nth consecutive failure.
func backoff(n int) time.Duration {
	d := backoffStart
	for i := 1; i < n && d < backoffMax; i++ {
		d *= 2
	}
	return min(d, backoffMax)
}

// jittered returns Interval * (1 +- Jitter).
func (p *Poller) jittered() time.Duration {
	r := min(max(p.Rand(), 0), 1)
	return time.Duration(float64(p.Interval) * (1 + p.Jitter*(2*r-1)))
}

// String describes a Status for logs; it holds classes and times only.
func (s Status) String() string {
	return fmt.Sprintf("source=%q err=%q next=%s blocked_until=%s stale=%t",
		s.Source, s.LastError, s.NextPoll.UTC().Format(time.RFC3339), s.BlockedUntil.UTC().Format(time.RFC3339), s.Stale)
}
