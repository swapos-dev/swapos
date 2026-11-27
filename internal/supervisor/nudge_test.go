package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// nudgeRuntime is the fake runtime with a Nudge that can fail.
type nudgeRuntime struct {
	*fakeRuntime
	err    error
	during func(j *job.Job) // runs inside Nudge
}

func (r *nudgeRuntime) Nudge(ctx context.Context, j *job.Job) error {
	_ = r.fakeRuntime.Nudge(ctx, j)
	if r.during != nil {
		r.during(j)
	}
	return r.err
}

func (e *env) withNudge() *nudgeRuntime {
	r := &nudgeRuntime{fakeRuntime: e.rt}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, r, e.nt)
	return r
}

// A job that answers every nudge and then goes quiet again gets one nudge per
// restart cycle and fails after a bounded number of launches.
func TestAnsweredNudgesStillEndInFailure(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	for i := 0; i < 100 && e.state("a") != job.Failed; i++ {
		before := e.rt.count("nudge")
		e.step(10 * time.Minute)
		if e.rt.count("nudge") > before { // the agent answers, then hangs
			e.clk.Advance(time.Second)
			o.LastProgress = e.clk.Now()
			e.tick()
			if st := e.state("a"); st != job.Running {
				t.Fatalf("want running after an answer, got %s", st)
			}
		}
	}
	if e.state("a") != job.Failed {
		t.Fatalf("job never failed: %v", e.rt.calls)
	}
	want := "start:a nudge:a restart:a nudge:a restart:a nudge:a restart:a nudge:a stop:a"
	if got := strings.Join(e.rt.calls, " "); got != want {
		t.Errorf("calls %q\nwant  %q", got, want)
	}
}

func TestNudgeDoesNotCountAsRestart(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.obs("a")
	e.step(10 * time.Minute)
	if j := e.get("a"); j.Restarts != 0 || j.Nudges != 1 || !j.NudgedAt.Equal(e.clk.Now()) {
		t.Fatalf("after nudge: %+v", j)
	}
	e.step(10 * time.Minute)
	if j := e.get("a"); j.Restarts != 1 || !j.NudgedAt.IsZero() {
		t.Fatalf("after restart: %+v", j)
	}
}

// The used nudge survives a daemon restart, whether the agent was adopted or had
// to be restarted by Reconcile.
func TestUsedNudgeSurvivesADaemonRestart(t *testing.T) {
	for name, alive := range map[string]bool{"agent still runs": true, "agent gone": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.submit(Spec{ID: "a"})
			e.obs("a")
			e.step(10 * time.Minute)
			if err := e.store.Close(); err != nil {
				t.Fatal(err)
			}
			st, err := job.Open(e.path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			e.store, e.rt = st, &fakeRuntime{}
			e.sup = New(DefaultConfig(), st, e.clk, e.probe, e.rt, e.nt)
			o := e.obs("a")
			o.ProcessAlive = alive
			if err := e.sup.Reconcile(e.ctx); err != nil {
				t.Fatal(err)
			}
			o.ProcessAlive = true
			e.rt.calls = nil
			e.step(10 * time.Minute)
			if got := strings.Join(e.rt.calls, " "); got != "restart:a" {
				t.Fatalf("calls %q, want a restart and no second nudge", got)
			}
		})
	}
}

// The nudge is on disk before the runtime acts, so a daemon that dies in the
// middle of it does not nudge again.
func TestNudgeIsRecordedBeforeItRuns(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	e.submit(Spec{ID: "a"})
	e.obs("a")
	ran := false
	r.during = func(*job.Job) {
		ran = true
		if j := e.get("a"); j.NudgedAt.IsZero() || j.Nudges != 1 {
			t.Errorf("stored during the nudge: %+v", j)
		}
	}
	e.step(10 * time.Minute)
	if !ran {
		t.Fatal("no nudge")
	}
}

func TestLimitIsNeverNudged(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(time.Hour)
	e.step(30 * time.Minute) // quiet long enough to stall
	if e.state("a") != job.SuspendedLimit || e.rt.count("nudge") != 0 || e.rt.count("restart") != 0 {
		t.Fatalf("%s %v", e.state("a"), e.rt.calls)
	}
}

// A limit that arrives after the nudge parks the job; the resume does not give
// the cycle another nudge.
func TestLimitAfterNudgeKeepsTheNudgeUsed(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	e.step(10 * time.Minute)
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(time.Hour)
	e.step(10 * time.Minute)
	if e.state("a") != job.SuspendedLimit || e.rt.count("restart") != 0 {
		t.Fatalf("%s %v", e.state("a"), e.rt.calls)
	}
	o.LimitHit = false
	e.step(time.Minute)
	e.step(time.Hour) // resumed after the reset
	e.step(10 * time.Minute)
	if e.rt.count("nudge") != 1 || e.rt.count("restart") != 1 {
		t.Fatalf("%v", e.rt.calls)
	}
}

// The checks that keep a job from being stalled also hold after its nudge.
func TestNudgedJobIsNotRestartedWhileBusyOrWaiting(t *testing.T) {
	for name, set := range map[string]func(*Observation, time.Time){
		"waiting on a child": func(o *Observation, _ time.Time) { o.WaitingOnChild = true },
		"busy tool":          func(o *Observation, now time.Time) { o.ToolRunning, o.Busy, o.ToolStartedAt = true, true, now },
	} {
		for _, answered := range []bool{false, true} {
			// Names stay distinct without Go's "#01" suffix, which would cut the
			// database path short (it is opened as a URI).
			t.Run(fmt.Sprintf("%s, answered %v", name, answered), func(t *testing.T) {
				e := newEnv(t)
				e.submit(Spec{ID: "a"})
				o := e.obs("a")
				e.step(10 * time.Minute)
				if answered {
					e.clk.Advance(time.Second)
					o.LastProgress = e.clk.Now()
					e.tick()
				}
				set(o, e.clk.Now())
				e.step(20 * time.Minute)
				if e.rt.count("restart") != 0 || e.rt.count("nudge") != 1 {
					t.Fatalf("calls %v", e.rt.calls)
				}
			})
		}
	}
}

// The kill worked and the launch did not: the dead agent is restarted once, and
// a failing restart is retried without being counted.
func TestFailedNudgeLaunchIsFollowedByARestart(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	r.err = errors.New("no eligible account")
	e.submit(Spec{ID: "a"})
	o := e.obs("a")
	e.clk.Advance(10 * time.Minute)
	if err := e.sup.Tick(e.ctx); err == nil || !strings.Contains(err.Error(), "no eligible account") {
		t.Fatalf("tick = %v", err)
	}
	if j := e.get("a"); j.State != job.Stalled || j.NudgedAt.IsZero() || j.Restarts != 0 {
		t.Fatalf("%+v", j)
	}
	o.ProcessAlive = false
	e.step(30 * time.Second)
	o.ProcessAlive = true
	if got := strings.Join(e.rt.calls, " "); got != "start:a nudge:a restart:a" {
		t.Fatalf("calls %q", got)
	}
	if j := e.get("a"); j.State != job.Running || j.Restarts != 1 {
		t.Fatalf("%+v", j)
	}
}

// A nudge that cannot even kill the agent is not repeated: the job moves on to
// the restart.
func TestFailedNudgeOfALiveAgentIsNotRepeated(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	r.err = errors.New("cgroup not empty")
	e.submit(Spec{ID: "a"})
	e.obs("a")
	e.clk.Advance(10 * time.Minute)
	_ = e.sup.Tick(e.ctx)
	e.step(time.Minute)
	e.step(9 * time.Minute)
	if got := strings.Join(e.rt.calls, " "); got != "start:a nudge:a restart:a" {
		t.Fatalf("calls %q", got)
	}
}

func TestNudgeThatLeavesTheJobAloneIsNotUsedUp(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	r.err = ErrHeldElsewhere
	e.submit(Spec{ID: "a"})
	e.obs("a")
	for range 2 {
		e.clk.Advance(10 * time.Minute)
		if err := e.sup.Tick(e.ctx); !errors.Is(err, ErrHeldElsewhere) {
			t.Fatalf("tick = %v", err)
		}
		if j := e.get("a"); j.State != job.Running || !j.NudgedAt.IsZero() || j.Nudges != 0 {
			t.Fatalf("%+v", j)
		}
	}
}

func TestNudgeInterruptedByShutdownIsNotUsedUp(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	e.submit(Spec{ID: "a"})
	e.obs("a")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	r.during, r.err = func(*job.Job) { cancel() }, context.Canceled
	e.clk.Advance(10 * time.Minute)
	if err := e.sup.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("tick = %v", err)
	}
	if j := e.get("a"); j.State != job.Running || !j.NudgedAt.IsZero() || j.Nudges != 0 {
		t.Fatalf("%+v", j)
	}
}

func TestPermanentLaunchFailureFailsTheJob(t *testing.T) {
	e := newEnv(t)
	r := e.withNudge()
	r.err = ErrPermanent
	e.submit(Spec{ID: "a"})
	e.obs("a")
	e.clk.Advance(10 * time.Minute)
	if err := e.sup.Tick(e.ctx); !errors.Is(err, ErrPermanent) {
		t.Fatalf("tick = %v", err)
	}
	if e.state("a") != job.Failed {
		t.Fatalf("state %s", e.state("a"))
	}
}
