package usage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
)

// fakeSource answers from a script; the last step repeats.
type fakeSource struct {
	name  string
	mu    sync.Mutex
	steps []step
	calls int
	clk   clock.Clock
	gate  chan struct{} // when set, Read blocks until it is closed
	in    chan struct{} // signalled when a Read has started
}

type step struct {
	pct float64
	err error
}

func (f *fakeSource) Name() string { return f.name }

func (f *fakeSource) Read(ctx context.Context, acct string) (account.Usage, error) {
	if f.in != nil {
		f.in <- struct{}{}
	}
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	i := min(f.calls, len(f.steps)-1)
	f.calls++
	s := f.steps[i]
	f.mu.Unlock()
	if s.err != nil {
		return account.Usage{}, s.err
	}
	now := f.clk.Now()
	return account.Usage{
		Windows:   map[string]account.WindowUsage{"5h": {UsedPct: s.pct, ResetsAt: now.Add(3 * time.Hour)}, "weekly": {UsedPct: s.pct / 2, ResetsAt: now.Add(48 * time.Hour)}},
		FetchedAt: now,
		Source:    f.name,
	}, nil
}

func (f *fakeSource) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newPoller(clk clock.Clock, srcs ...Source) *Poller {
	return &Poller{Sources: srcs, Clock: clk, Rand: func() float64 { return 0.5 }}
}

func ok(pct float64) step { return step{pct: pct} }

func TestPollerSuccessAndCadence(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(10), ok(20), ok(30)}}
	var updates []account.Usage
	p := newPoller(clk, src)
	p.OnUpdate = func(a string, u account.Usage) {
		if a != "main" {
			t.Errorf("OnUpdate account %q", a)
		}
		updates = append(updates, u)
	}
	p.Add("main")
	p.Add("main") // idempotent
	ctx := context.Background()

	if u, st := p.Get("main"); !u.FetchedAt.IsZero() || st.Source != "" || !st.NextPoll.Equal(t0) {
		t.Fatalf("before first poll: %+v %+v", u, st)
	}
	p.Tick(ctx)
	u, st := p.Get("main")
	if u.Windows["5h"].UsedPct != 10 || st.Source != "endpoint" || st.LastError != "" || !st.NextPoll.Equal(t0.Add(DefaultInterval)) {
		t.Fatalf("after poll: %+v %+v", u, st)
	}
	// Not due yet: nothing happens.
	clk.Advance(DefaultInterval - time.Second)
	p.Tick(ctx)
	if src.count() != 1 {
		t.Fatalf("polled early: %d", src.count())
	}
	clk.Advance(time.Second)
	p.Tick(ctx)
	if src.count() != 2 || len(updates) != 2 || updates[1].Windows["5h"].UsedPct != 20 {
		t.Fatalf("second poll: calls=%d updates=%d", src.count(), len(updates))
	}
	if _, st := p.Get("main"); st.String() == "" || !st.LastSuccess.Equal(clk.Now()) {
		t.Fatalf("status: %+v", st)
	}
}

func TestPollerJitterBounds(t *testing.T) {
	for _, tc := range []struct {
		r    float64
		want time.Duration
	}{
		{0, 162 * time.Second},
		{0.5, 180 * time.Second},
		{1, 198 * time.Second},
		{-3, 162 * time.Second}, // out-of-range Rand is clamped
		{7, 198 * time.Second},
	} {
		clk := clock.NewFake(t0)
		p := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}})
		p.Rand = func() float64 { return tc.r }
		p.Add("a")
		p.Tick(context.Background())
		if _, st := p.Get("a"); st.NextPoll.Sub(t0) != tc.want {
			t.Errorf("r=%v next=%v want %v", tc.r, st.NextPoll.Sub(t0), tc.want)
		}
	}
	// Jitter off, custom interval.
	clk := clock.NewFake(t0)
	p := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}})
	p.Jitter, p.Interval = -1, time.Minute
	p.Rand = func() float64 { return 1 }
	p.Add("a")
	p.Tick(context.Background())
	if _, st := p.Get("a"); st.NextPoll.Sub(t0) != time.Minute {
		t.Fatalf("next = %v", st.NextPoll.Sub(t0))
	}
	// Default Rand stays within bounds.
	p = &Poller{Clock: clk}
	p.init()
	for range 200 {
		if d := p.jittered(); d < 162*time.Second || d > 198*time.Second {
			t.Fatalf("jitter out of bounds: %v", d)
		}
	}
}

func TestPollerBackoffSequence(t *testing.T) {
	clk := clock.NewFake(t0)
	boom := ErrServer
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{{err: boom}, ok(5)}}
	p := newPoller(clk, src)
	p.Add("a")
	ctx := context.Background()
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	src.steps = []step{{err: boom}}
	for i, w := range want {
		p.Tick(ctx)
		_, st := p.Get("a")
		if got := st.NextPoll.Sub(clk.Now()); got != w || st.LastError != "server" {
			t.Fatalf("failure %d: next in %v (want %v) err %q", i+1, got, w, st.LastError)
		}
		if st.BlockedUntil.Sub(clk.Now()) != w {
			t.Fatalf("failure %d: blocked until %v", i+1, st.BlockedUntil)
		}
		clk.Advance(w - time.Second)
		p.Tick(ctx) // too early
		if src.count() != i+1 {
			t.Fatalf("polled during backoff")
		}
		clk.Advance(time.Second)
	}
	// Success resets the sequence and keeps the cadence.
	src.mu.Lock()
	src.steps, src.calls = []step{ok(5), {err: boom}}, 0
	src.mu.Unlock()
	p.Tick(ctx)
	if _, st := p.Get("a"); st.LastError != "" || st.NextPoll.Sub(clk.Now()) != DefaultInterval || !st.BlockedUntil.IsZero() {
		t.Fatalf("after success: %+v", st)
	}
	clk.Advance(DefaultInterval)
	p.Tick(ctx) // fails again: back to 30 s, not 10 min
	if _, st := p.Get("a"); st.NextPoll.Sub(clk.Now()) != 30*time.Second {
		t.Fatalf("backoff not reset: %v", st.NextPoll.Sub(clk.Now()))
	}
}

func TestBackoffFunc(t *testing.T) {
	for n, w := range map[int]time.Duration{1: 30 * time.Second, 2: time.Minute, 5: 8 * time.Minute, 6: 10 * time.Minute, 50: 10 * time.Minute} {
		if backoff(n) != w {
			t.Errorf("backoff(%d) = %v want %v", n, backoff(n), w)
		}
	}
}

func TestPollerRateLimitBlock(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{
		{err: &RateLimitedError{RetryAfter: 2 * time.Minute}},
		{err: &RateLimitedError{Saturated: true}},
		ok(7),
	}}
	p := newPoller(clk, src)
	p.Add("a")
	ctx := context.Background()
	p.Tick(ctx)
	_, st := p.Get("a")
	block := 2*time.Minute + 15*time.Minute
	if st.LastError != "rate_limited" || st.BlockedUntil != t0.Add(block) || st.NextPoll != t0.Add(block) {
		t.Fatalf("429: %+v", st)
	}
	// A manual refresh honours the block, even long after MinSpacing.
	clk.Advance(10 * time.Minute)
	err := p.Refresh(ctx, "a")
	var be *BlockedError
	if !errors.Is(err, ErrBlocked) || !errors.As(err, &be) || !be.Until.Equal(t0.Add(block)) || err.Error() == "" {
		t.Fatalf("refresh during block: %v", err)
	}
	if src.count() != 1 {
		t.Fatal("request sent during block")
	}
	// After the block: saturated answer waits 15 min.
	clk.Advance(block)
	if err := p.Refresh(ctx, "a"); ErrorClass(err) != "saturated" {
		t.Fatalf("refresh: %v", err)
	}
	if _, st := p.Get("a"); st.BlockedUntil != clk.Now().Add(15*time.Minute) || st.LastError != "saturated" {
		t.Fatalf("saturated: %+v", st)
	}
	clk.Advance(15 * time.Minute)
	if err := p.Refresh(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if u, st := p.Get("a"); u.Windows["5h"].UsedPct != 7 || !st.BlockedUntil.IsZero() {
		t.Fatalf("recovered: %+v %+v", u, st)
	}
}

func TestPollerRefreshSpacingAndUnknown(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1), ok(2)}}
	p := newPoller(clk, src)
	ctx := context.Background()
	if err := p.Refresh(ctx, "nope"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("unknown: %v", err)
	}
	if u, _ := p.Get("nope"); !u.FetchedAt.IsZero() {
		t.Fatal("unknown account has usage")
	}
	if err := p.Limit("nope", claude.LimitEvent{}); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("limit unknown: %v", err)
	}
	p.Add("a")
	if err := p.Refresh(ctx, "a"); err != nil { // first attempt: no spacing yet
		t.Fatal(err)
	}
	clk.Advance(29 * time.Second)
	err := p.Refresh(ctx, "a")
	var ts *TooSoonError
	if !errors.Is(err, ErrTooSoon) || !errors.As(err, &ts) || !ts.Until.Equal(t0.Add(30*time.Second)) || err.Error() == "" {
		t.Fatalf("too soon: %v", err)
	}
	clk.Advance(time.Second)
	if err := p.Refresh(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if u, _ := p.Get("a"); u.Windows["5h"].UsedPct != 2 || src.count() != 2 {
		t.Fatalf("calls %d", src.count())
	}
}

func TestPollerFirstSourceWinsAndFallback(t *testing.T) {
	clk := clock.NewFake(t0)
	first := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(10)}}
	second := &fakeSource{name: "header", clk: clk, steps: []step{ok(99)}}
	p := newPoller(clk, first, second)
	p.Add("a")
	p.Tick(context.Background())
	if u, st := p.Get("a"); u.Windows["5h"].UsedPct != 10 || st.Source != "endpoint" || second.count() != 0 {
		t.Fatalf("%+v %+v", u, st)
	}

	// First source fails: the second answers; the first sits out its backoff.
	clk2 := clock.NewFake(t0)
	first = &fakeSource{name: "endpoint", clk: clk2, steps: []step{{err: &RateLimitedError{RetryAfter: time.Minute}}, ok(11)}}
	second = &fakeSource{name: "header", clk: clk2, steps: []step{ok(50)}}
	p = newPoller(clk2, first, second)
	p.Add("a")
	p.Tick(context.Background())
	u, st := p.Get("a")
	if u.Windows["5h"].UsedPct != 50 || st.Source != "header" || st.LastError != "rate_limited" || !st.BlockedUntil.IsZero() {
		t.Fatalf("fallback: %+v %+v", u, st)
	}
	clk2.Advance(DefaultInterval) // first is blocked until 16 min
	p.Tick(context.Background())
	if first.count() != 1 || second.count() != 2 {
		t.Fatalf("first=%d second=%d", first.count(), second.count())
	}
	clk2.Advance(16 * time.Minute)
	p.Tick(context.Background())
	if u, st := p.Get("a"); u.Windows["5h"].UsedPct != 11 || st.Source != "endpoint" {
		t.Fatalf("back on first: %+v %+v", u, st)
	}
}

func TestPollerStaleAndWindowReset(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(80), {err: ErrUnauthorized}}}
	p := newPoller(clk, src)
	p.Add("a")
	ctx := context.Background()
	p.Tick(ctx)

	// Failed polls keep the last good reading ...
	clk.Advance(DefaultInterval)
	p.Tick(ctx)
	u, st := p.Get("a")
	if u.Windows["5h"].UsedPct != 80 || st.LastError != "unauthorized" || st.Stale {
		t.Fatalf("kept: %+v %+v", u, st)
	}
	// ... until the 5h window resets (3h after the reading): that window is 0 %.
	clk.Advance(3 * time.Hour)
	p.Tick(ctx)
	p2 := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(80)}})
	p2.StaleAfter = 24 * time.Hour
	p2.Add("a")
	p2.Tick(ctx)
	clk.Advance(3 * time.Hour)
	u, _ = p2.Get("a")
	if w := u.Windows["5h"]; w.UsedPct != 0 || !w.ResetsAt.IsZero() {
		t.Fatalf("5h after reset: %+v", w)
	}
	if w := u.Windows["weekly"]; w.UsedPct != 40 || w.ResetsAt.IsZero() {
		t.Fatalf("weekly must stay: %+v", w)
	}
	// Stale: older than StaleAfter means unknown.
	u, st = p.Get("a")
	if !u.FetchedAt.IsZero() || len(u.Windows) != 0 || !st.Stale {
		t.Fatalf("stale: %+v %+v", u, st)
	}
}

func TestPollerLimitEvent(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(20), ok(30)}}
	var got []account.Usage
	p := newPoller(clk, src)
	p.OnUpdate = func(_ string, u account.Usage) { got = append(got, u) }
	p.Add("a")
	ctx := context.Background()
	p.Tick(ctx)
	got = nil

	resets := t0.Add(2 * time.Hour)
	if err := p.Limit("a", claude.LimitEvent{RateLimitType: "five_hour", ResetsAt: resets}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("OnUpdate calls: %d", len(got))
	}
	u, _ := p.Get("a")
	if w := u.Windows["5h"]; w.UsedPct != 100 || !w.ResetsAt.Equal(resets) || u.Source != SourceLimitEvent {
		t.Fatalf("event: %+v", u)
	}
	if u.Windows["weekly"].UsedPct != 10 {
		t.Fatalf("weekly must keep the poll value: %+v", u.Windows["weekly"])
	}
	// The event holds beyond StaleAfter (until it resets) and keeps the usage known.
	clk.Advance(DefaultStaleAfter + time.Minute)
	u, st := p.Get("a")
	if u.FetchedAt.IsZero() || u.Windows["5h"].UsedPct != 100 || !st.Stale {
		t.Fatalf("event after stale: %+v %+v", u, st)
	}
	if _, ok := u.Windows["weekly"]; ok {
		t.Fatal("stale poll window must be dropped")
	}
	// A newer poll replaces the event for the windows it reports.
	p.Tick(ctx)
	u, _ = p.Get("a")
	if u.Windows["5h"].UsedPct != 30 || u.Source != "endpoint" {
		t.Fatalf("newer poll: %+v", u)
	}
	// An event that has passed carries nothing.
	n := len(got)
	if err := p.Limit("a", claude.LimitEvent{RateLimitType: "seven_day", ResetsAt: clk.Now().Add(-time.Minute)}); err != nil || len(got) != n {
		t.Fatalf("past event: %v %d", err, len(got))
	}
	// The event expires with its window.
	if err := p.Limit("a", claude.LimitEvent{RateLimitType: "seven_day_opus", ResetsAt: clk.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if u, _ := p.Get("a"); u.Windows["weekly:opus"].UsedPct != 100 {
		t.Fatalf("opus event: %+v", u.Windows)
	}
	clk.Advance(time.Hour)
	if u, _ := p.Get("a"); len(u.Windows) != 0 && u.Windows["weekly:opus"].UsedPct != 0 {
		t.Fatalf("expired event: %+v", u.Windows)
	}
}

func TestPollerLimitBeforeAnyPoll(t *testing.T) {
	clk := clock.NewFake(t0)
	p := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}})
	p.Add("a")
	if err := p.Limit("a", claude.LimitEvent{ResetsAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	u, _ := p.Get("a")
	if u.Windows["5h"].UsedPct != 100 || u.Windows["weekly"].UsedPct != 100 || !u.FetchedAt.Equal(t0) {
		t.Fatalf("unknown type must limit both: %+v", u)
	}
}

func TestApplyLimit(t *testing.T) {
	base := account.Usage{Windows: map[string]account.WindowUsage{"5h": {UsedPct: 10}, "weekly": {UsedPct: 20}}, FetchedAt: t0.Add(-time.Hour), Source: "endpoint"}
	r := t0.Add(time.Hour)
	for ty, want := range map[string][]string{
		"five_hour":        {"5h"},
		"seven_day":        {"weekly"},
		"seven_day_opus":   {"weekly:opus"},
		"SEVEN_DAY_Sonnet": {"weekly:sonnet"},
		"seven_day_xyz":    {"5h", "weekly"},
		"":                 {"5h", "weekly"},
		"banana":           {"5h", "weekly"},
	} {
		out := ApplyLimit(base, claude.LimitEvent{RateLimitType: ty, ResetsAt: r}, t0)
		if out.Source != "limit-event" || !out.FetchedAt.Equal(t0) {
			t.Errorf("%q: meta %+v", ty, out)
		}
		for _, w := range want {
			if x := out.Windows[w]; x.UsedPct != 100 || !x.ResetsAt.Equal(r) {
				t.Errorf("%q: window %s = %+v", ty, w, x)
			}
		}
	}
	if base.Windows["5h"].UsedPct != 10 || base.Source != "endpoint" {
		t.Fatal("input was modified")
	}
	if out := ApplyLimit(base, claude.LimitEvent{ResetsAt: t0}, t0); out.Source != "endpoint" {
		t.Fatal("past event must not change usage")
	}
}

func TestPollerSingleFlightAndRemove(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}, gate: make(chan struct{}), in: make(chan struct{}, 4)}
	p := newPoller(clk, src)
	p.Add("a")
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { done <- p.Refresh(ctx, "a") }()
	<-src.in // the request is in flight
	if _, st := p.Get("a"); !st.InFlight {
		t.Fatal("not in flight")
	}
	if err := p.Refresh(ctx, "a"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second refresh: %v", err)
	}
	p.Tick(ctx) // due, but in flight: skipped
	close(src.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if src.count() != 1 {
		t.Fatalf("calls = %d", src.count())
	}

	// Remove during a poll discards the result.
	src2 := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}, gate: make(chan struct{}), in: make(chan struct{}, 4)}
	var updates atomic.Int32
	p2 := newPoller(clk, src2)
	p2.OnUpdate = func(string, account.Usage) { updates.Add(1) }
	p2.Add("a")
	go func() { done <- p2.Refresh(ctx, "a") }()
	<-src2.in
	p2.Remove("a")
	close(src2.gate)
	if err := <-done; !errors.Is(err, ErrUnknownAccount) || updates.Load() != 0 {
		t.Fatalf("remove: %v updates=%d", err, updates.Load())
	}
	if _, st := p2.Get("a"); st != (Status{}) {
		t.Fatalf("removed account has status: %+v", st)
	}
}

func TestPollerEmptyReadingIsAnError(t *testing.T) {
	clk := clock.NewFake(t0)
	p := newPoller(clk, srcFunc(func() (account.Usage, error) { return account.Usage{FetchedAt: t0}, nil }))
	p.Add("a")
	if err := p.Refresh(context.Background(), "a"); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("%v", err)
	}
}

type srcFunc func() (account.Usage, error)

func (srcFunc) Name() string { return "func" }
func (f srcFunc) Read(context.Context, string) (account.Usage, error) {
	return f()
}

func TestPollerZeroFetchedAtGetsNow(t *testing.T) {
	clk := clock.NewFake(t0)
	p := newPoller(clk, srcFunc(func() (account.Usage, error) {
		return account.Usage{Windows: map[string]account.WindowUsage{"5h": {UsedPct: 3}}}, nil
	}))
	p.Add("a")
	if err := p.Refresh(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if u, _ := p.Get("a"); !u.FetchedAt.Equal(t0) {
		t.Fatalf("%+v", u)
	}
}

func TestPollerRunWithFakeClock(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}}
	p := newPoller(clk, src)
	p.Jitter = -1
	ctx, cancel := context.WithCancel(context.Background())
	var sleeps []time.Duration
	p.Sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		if len(sleeps) == 4 {
			cancel()
			return ctx.Err()
		}
		clk.Advance(d)
		return nil
	}
	p.Add("a")
	if err := p.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	// Poll at t0, sleep 1 min (cap) three times, due again at 3 min: second poll.
	if src.count() != 2 {
		t.Fatalf("calls = %d sleeps = %v", src.count(), sleeps)
	}
	for _, d := range sleeps {
		if d < minIdleWait || d > maxIdleWait {
			t.Fatalf("sleep %v out of range", d)
		}
	}
	// Already-canceled context returns at once.
	if err := p.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run canceled: %v", err)
	}
	// With no accounts Run idles for the cap.
	empty := newPoller(clk)
	if d := empty.untilNext(); d != maxIdleWait {
		t.Fatalf("idle = %v", d)
	}
}

func TestPollerRunDefaultSleepAndWake(t *testing.T) {
	clk := clock.NewFake(t0)
	p := newPoller(clk, &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1)}})
	p.init()
	ctx, cancel := context.WithCancel(context.Background())
	// A short real timer fires.
	if err := p.sleepReal(ctx, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// A wake ends a long sleep.
	p.kick()
	if err := p.sleepReal(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := p.sleepReal(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
}

func TestPollerConcurrentGetRefresh(t *testing.T) {
	clk := clock.NewFake(t0)
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(1), ok(2), {err: ErrServer}, ok(3)}}
	p := newPoller(clk, src)
	for _, n := range []string{"a", "b", "c"} {
		p.Add(n)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			names := []string{"a", "b", "c"}
			for j := range 50 {
				n := names[(i+j)%3]
				switch j % 5 {
				case 0:
					_ = p.Refresh(ctx, n)
				case 1:
					p.Tick(ctx)
				case 2:
					_ = p.Limit(n, claude.LimitEvent{RateLimitType: "five_hour", ResetsAt: clk.Now().Add(time.Hour)})
				case 3:
					p.Add("d")
					p.Remove("d")
				default:
					u, st := p.Get(n)
					_, _ = u, st
				}
				clk.Advance(time.Second)
			}
		}()
	}
	wg.Wait()
}
