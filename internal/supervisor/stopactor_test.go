package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

// stopHook runs during runs once, inside the first Stop, as a Tick on another
// goroutine would while Stop blocks.
type stopHook struct {
	*fakeRuntime
	during func(ctx context.Context) error
}

func (r *stopHook) Stop(ctx context.Context, j *job.Job) error {
	if f := r.during; f != nil {
		r.during = nil
		if err := f(ctx); err != nil {
			return err
		}
	}
	return r.fakeRuntime.Stop(ctx, j)
}

func childKinds(e *env, parent string, final job.State) []string {
	e.t.Helper()
	evs, err := e.store.Events(e.ctx, parent)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if strings.Contains(ev.Detail, "→ "+string(final)+": ") {
			out = append(out, ev.Kind)
		}
	}
	return out
}

func newStopEnv(t *testing.T) (*env, *stopHook) {
	e := newEnv(t)
	rt := &stopHook{fakeRuntime: e.rt}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	e.submit(Spec{ID: "a"})
	return e, rt
}

// The child's end is the parent's doing also when a Tick records it while the
// parent's kill is still stopping the process.
func TestEndRecordedDuringAKillIsSelfCaused(t *testing.T) {
	for _, c := range []struct {
		name  string
		obs   Observation
		final job.State
		setup func(*job.Job)
	}{
		{"exit 0", Observation{ExitedOK: true}, job.Done, func(*job.Job) {}},
		{"non-zero", Observation{}, job.Failed, func(j *job.Job) { j.Restarts = DefaultConfig().MaxRestarts }},
	} {
		e, rt := newStopEnv(t)
		j, _ := e.store.Get(e.ctx, "a")
		c.setup(j)
		if err := e.store.Save(e.ctx, j); err != nil {
			t.Fatal(err)
		}
		rt.during = func(context.Context) error {
			e.probe.obs["a"] = &c.obs
			return e.sup.Tick(context.Background()) // no actor in this context
		}
		if err := e.sup.Cancel(WithActor(e.ctx, "parent"), "a", "enough"); err != nil {
			t.Fatal(err)
		}
		if got := childKinds(e, "parent", c.final); len(got) != 1 || got[0] != job.EvChildSelf {
			t.Errorf("%s: the %s event is %v, want %s", c.name, c.final, got, job.EvChildSelf)
		}
	}
}

// Without the parent as actor, the same race stays news for the parent.
func TestEndDuringAnotherKillIsReported(t *testing.T) {
	for _, ctxOf := range []func(context.Context) context.Context{
		func(c context.Context) context.Context { return c },                           // the user
		func(c context.Context) context.Context { return WithActor(c, "grandparent") }, // an ancestor
	} {
		e, rt := newStopEnv(t)
		rt.during = func(context.Context) error {
			e.probe.obs["a"] = &Observation{ExitedOK: true}
			return e.sup.Tick(context.Background())
		}
		if err := e.sup.Cancel(ctxOf(e.ctx), "a", "x"); err != nil {
			t.Fatal(err)
		}
		if got := childKinds(e, "parent", job.Done); len(got) != 1 || got[0] != job.EvChild {
			t.Errorf("done event is %v", got)
		}
	}
}

func TestFailedKillForgetsTheActor(t *testing.T) {
	e, rt := newStopEnv(t)
	rt.during = func(context.Context) error { return errors.New("cgroup stuck") }
	if err := e.sup.Cancel(WithActor(e.ctx, "parent"), "a", "x"); err == nil {
		t.Fatal("no error")
	}
	e.probe.obs["a"] = &Observation{ExitedOK: true}
	e.tick()
	if got := childKinds(e, "parent", job.Done); len(got) != 1 || got[0] != job.EvChild {
		t.Errorf("done event is %v", got)
	}
}

// A caller that hangs up does not abort its own kill half way.
func TestKillByAJobSurvivesAHangUp(t *testing.T) {
	e, rt := newStopEnv(t)
	ctx, hangUp := context.WithCancel(e.ctx)
	rt.during = func(stop context.Context) error {
		hangUp()
		return stop.Err()
	}
	if err := e.sup.Cancel(WithActor(ctx, "parent"), "a", "x"); err != nil {
		t.Fatal(err)
	}
	if e.state("a") != job.Cancelled {
		t.Fatalf("state %s", e.state("a"))
	}
}

func TestNewRunsAndRestartsForgetTheActor(t *testing.T) {
	e, _ := newStopEnv(t)
	actorOf := func() string {
		by, err := e.store.StopActor(e.ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		return by
	}
	set := func() {
		if err := e.store.SetStopActor(e.ctx, "a", "parent"); err != nil {
			t.Fatal(err)
		}
	}
	// A daemon restart in the middle of a kill.
	set()
	if err := e.sup.Reconcile(e.ctx); err != nil {
		t.Fatal(err)
	}
	if actorOf() != "" {
		t.Error("kept over a restart")
	}
	if err := e.sup.Cancel(WithActor(e.ctx, "parent"), "a", "x"); err != nil {
		t.Fatal(err)
	}
	if actorOf() != "parent" {
		t.Error("not recorded")
	}
	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if actorOf() != "" {
		t.Error("kept over a retry")
	}
}
