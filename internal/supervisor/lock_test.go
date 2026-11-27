package supervisor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// gateRuntime tracks which jobs have an agent and can hold one operation on one
// job until the test lets it go, as a slow kill and launch would.
type gateRuntime struct {
	mu       sync.Mutex
	running  map[string]bool
	launches map[string]int
	gate     string // "op:job" to hold
	entered  chan struct{}
	release  chan struct{}
}

func newGateRuntime() *gateRuntime {
	return &gateRuntime{running: map[string]bool{}, launches: map[string]int{}}
}

// hold makes the next call of op on job id block until release is closed.
func (r *gateRuntime) hold(op, id string) (entered <-chan struct{}, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	in, out := make(chan struct{}), make(chan struct{})
	r.gate, r.entered, r.release = op+":"+id, in, out
	return in, func() { close(out) }
}

func (r *gateRuntime) op(op string, j *job.Job, runs bool) error {
	r.mu.Lock()
	if r.gate == op+":"+j.ID {
		r.gate = ""
		in, out := r.entered, r.release
		r.mu.Unlock()
		close(in)
		<-out
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	r.running[j.ID] = runs
	if runs {
		r.launches[j.ID]++
	}
	return nil
}

func (r *gateRuntime) state(id string) (running bool, launches int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[id], r.launches[id]
}

func (r *gateRuntime) Start(_ context.Context, j *job.Job) error { return r.op("start", j, true) }
func (r *gateRuntime) Nudge(_ context.Context, j *job.Job) error { return r.op("nudge", j, true) }
func (r *gateRuntime) Restart(_ context.Context, j *job.Job) error {
	return r.op("restart", j, true)
}
func (r *gateRuntime) Handoff(_ context.Context, j *job.Job) error {
	return r.op("handoff", j, true)
}
func (r *gateRuntime) Stop(_ context.Context, j *job.Job) error { return r.op("stop", j, false) }
func (r *gateRuntime) CanResume(context.Context, *job.Job) bool { return true }

func newGateEnv(t *testing.T) (*env, *gateRuntime) {
	e := newEnv(t)
	rt := newGateRuntime()
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, nil)
	return e, rt
}

func async(f func() error) <-chan error {
	c := make(chan error, 1)
	go func() { c <- f() }()
	return c
}

func recv[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: timed out (deadlock?)", what)
		panic("unreachable")
	}
}

func stillBlocked(t *testing.T, what string, c <-chan error) {
	t.Helper()
	select {
	case err := <-c:
		t.Fatalf("%s did not wait for the job: %v", what, err)
	case <-time.After(50 * time.Millisecond):
	}
}

// Cancel and Pause issued while a Tick is inside a nudge or restart wait for it,
// then win: the job keeps their state and has no agent.
func TestControlDuringNudgeAndRestartWins(t *testing.T) {
	for _, op := range []string{"nudge", "restart"} {
		for _, c := range []struct {
			name  string
			run   func(*Supervisor, context.Context) error
			final job.State
		}{
			{"cancel", func(s *Supervisor, ctx context.Context) error { return s.Cancel(ctx, "a", "x") }, job.Cancelled},
			{"cancel by a job", func(s *Supervisor, ctx context.Context) error {
				return s.Cancel(WithActor(ctx, "parent"), "a", "x")
			}, job.Cancelled},
			{"pause", func(s *Supervisor, ctx context.Context) error { return s.Pause(ctx, "a", "x") }, job.Paused},
		} {
			t.Run(op+" then "+c.name, func(t *testing.T) {
				e, rt := newGateEnv(t)
				e.submit(Spec{ID: "a"})
				o := e.obs("a")
				if op == "restart" {
					e.step(10 * time.Minute) // uses the nudge
				}
				entered, release := rt.hold(op, "a")
				e.clk.Advance(10 * time.Minute)
				tick := async(func() error { return e.sup.Tick(e.ctx) })
				recv(t, "tick enters "+op, entered)
				control := async(func() error { return c.run(e.sup, e.ctx) })
				stillBlocked(t, c.name, control)
				release()
				if err := recv(t, "tick", tick); err != nil {
					t.Fatal(err)
				}
				if err := recv(t, c.name, control); err != nil {
					t.Fatal(err)
				}
				_, before := rt.state("a")
				o.ProcessAlive = false
				e.step(time.Hour)
				running, launches := rt.state("a")
				if st := e.state("a"); st != c.final || running || launches != before {
					t.Fatalf("state %s, running %v, launches %d → %d", st, running, before, launches)
				}
			})
		}
	}
}

// A job cancelled between the Tick's listing and its turn is read again and left
// alone; the cancel does not wait for the job the Tick is busy with.
func TestTickReadsEachJobUnderItsLock(t *testing.T) {
	e, rt := newGateEnv(t)
	e.submit(Spec{ID: "a"})
	e.clk.Advance(time.Second)
	e.submit(Spec{ID: "b"})
	e.obs("a").ProcessAlive = false
	e.obs("b").ProcessAlive = false
	entered, release := rt.hold("restart", "a")
	tick := async(func() error { return e.sup.Tick(e.ctx) })
	recv(t, "tick enters restart", entered)
	if err := recv(t, "cancel of b", async(func() error { return e.sup.Cancel(e.ctx, "b", "x") })); err != nil {
		t.Fatal(err)
	}
	release()
	if err := recv(t, "tick", tick); err != nil {
		t.Fatal(err)
	}
	if running, launches := rt.state("b"); e.state("b") != job.Cancelled || running || launches != 1 {
		t.Fatalf("b: %s, running %v, launches %d", e.state("b"), running, launches)
	}
}

// A Tick does not wait for a job that a control operation holds.
func TestTickSkipsALockedJob(t *testing.T) {
	e, rt := newGateEnv(t)
	e.submit(Spec{ID: "a"})
	e.submit(Spec{ID: "b"})
	e.obs("a").ProcessAlive = false
	e.obs("b").ProcessAlive = false
	entered, release := rt.hold("stop", "a")
	cancel := async(func() error { return e.sup.Cancel(e.ctx, "a", "x") })
	recv(t, "cancel enters stop", entered)
	if err := recv(t, "tick", async(func() error { return e.sup.Tick(e.ctx) })); err != nil {
		t.Fatal(err)
	}
	if _, launches := rt.state("a"); launches != 1 {
		t.Fatalf("a was restarted during its kill")
	}
	if _, launches := rt.state("b"); launches != 2 {
		t.Fatalf("b was not handled")
	}
	release()
	if err := recv(t, "cancel", cancel); err != nil {
		t.Fatal(err)
	}
}

// Every control operation waits for the job's lock, and a user's gives up when
// its caller does; a job's kill does not.
func TestControlOperationsTakeTheJobLock(t *testing.T) {
	for name, run := range map[string]func(*Supervisor, context.Context) error{
		"cancel": func(s *Supervisor, ctx context.Context) error { return s.Cancel(ctx, "a", "x") },
		"pause":  func(s *Supervisor, ctx context.Context) error { return s.Pause(ctx, "a", "x") },
		"resume": func(s *Supervisor, ctx context.Context) error { return s.Resume(ctx, "a") },
		"retry":  func(s *Supervisor, ctx context.Context) error { return s.Retry(ctx, "a") },
		"wake":   func(s *Supervisor, ctx context.Context) error { return s.Wake(ctx, "a", job.Event{JobID: "a"}) },
		"submit": func(s *Supervisor, ctx context.Context) error {
			_, err := s.Submit(ctx, Spec{ID: "a"})
			return err
		},
		"submit with spec": func(s *Supervisor, ctx context.Context) error {
			_, err := s.SubmitWithSpec(ctx, Spec{ID: "a"}, job.RunSpec{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := newGateEnv(t)
			e.submit(Spec{ID: "a"})
			unlock, ok := e.sup.locks.tryLock("a")
			if !ok {
				t.Fatal("lock not free")
			}
			ctx, hangUp := context.WithCancel(e.ctx)
			waiting := async(func() error { return run(e.sup, ctx) })
			stillBlocked(t, name, waiting)
			hangUp()
			if err := recv(t, name, waiting); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			unlock()
			if e.state("a") != job.Running {
				t.Fatalf("state %s", e.state("a"))
			}
			if n := len(e.sup.locks.m); n != 0 {
				t.Fatalf("%d lock entries left", n)
			}
		})
	}
	t.Run("a job's kill outlives its caller", func(t *testing.T) {
		e, _ := newGateEnv(t)
		e.submit(Spec{ID: "a"})
		unlock, _ := e.sup.locks.tryLock("a")
		ctx, hangUp := context.WithCancel(WithActor(e.ctx, "parent"))
		waiting := async(func() error { return e.sup.Cancel(ctx, "a", "x") })
		hangUp()
		stillBlocked(t, "kill", waiting)
		unlock()
		if err := recv(t, "kill", waiting); err != nil || e.state("a") != job.Cancelled {
			t.Fatalf("err %v, state %s", err, e.state("a"))
		}
	})
}

// Many operations at once on a parent and its child neither deadlock nor leave an
// agent behind a finished job.
func TestConcurrentControlAndTicks(t *testing.T) {
	e, rt := newGateEnv(t)
	e.submit(Spec{ID: "parent", ParentID: "root"})
	e.submit(Spec{ID: "child", ParentID: "parent"})
	var wg sync.WaitGroup
	for _, id := range []string{"parent", "child"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = e.sup.Pause(e.ctx, id, "x")
				_ = e.sup.Resume(e.ctx, id)
			}
			if err := e.sup.Cancel(WithActor(e.ctx, "parent"), id, "x"); err != nil {
				t.Error(err)
			}
		}()
	}
	done := async(func() error {
		for range 100 {
			e.clk.Advance(10 * time.Minute)
			if err := e.sup.Tick(e.ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err := recv(t, "ticks", done); err != nil {
		t.Fatal(err)
	}
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	recv(t, "control", all)
	for _, id := range []string{"parent", "child"} {
		if running, _ := rt.state(id); running || e.state(id) != job.Cancelled {
			t.Errorf("%s: %s, running %v", id, e.state(id), running)
		}
	}
}
