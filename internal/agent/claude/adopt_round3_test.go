package claude

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

const otherSession = "22222222-2222-4333-8444-555555555555"

// stored saves a job in the given state, as an earlier daemon left it.
func (f *reconcileFixture) stored(t *testing.T, id, session string, state job.State) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0).UTC()
	j := &job.Job{ID: id, Session: session, Account: "acct-a", State: state,
		CreatedAt: now, StartedAt: now, LastProgress: now, ResetAt: now.Add(time.Hour)}
	if err := f.jobs.Save(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}

// liveAgent gives job id a populated cgroup with an agent process of session.
func (f *reconcileFixture) liveAgent(t *testing.T, id, session string, pid int) *popCgroup {
	t.Helper()
	g := f.cgroupOf(t, id)
	f.job = &job.Job{ID: id}
	f.proc(t, pid, f.bin, f.agentArgs(session)...)
	return g
}

func assertUntouched(t *testing.T, f *reconcileFixture) {
	t.Helper()
	for _, e := range f.rec.get() {
		if strings.HasPrefix(e, "killed:") || e == "kill" || e == "start" || e == "release" {
			t.Fatalf("nothing may be killed, started or released: %v", f.rec.get())
		}
	}
}

// Finding 1: a shutdown during Reconcile (here: inside Acquire) kills nothing
// and releases nothing.
func TestReconcileCancelledInsideAcquireKillsNothing(t *testing.T) {
	for name, failOn := range map[string]int{"first job": 1, "second job": 2} {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.running(t, "job1", adoptSession, 0)
			f.running(t, "job2", otherSession, 0)
			f.liveAgent(t, "job1", adoptSession, 500)
			f.liveAgent(t, "job2", otherSession, 600)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			acquire, n := f.rt.cfg.Acquire, 0
			f.rt.cfg.Acquire = func(c context.Context, account string) (string, func() error, error) {
				if n++; n == failOn {
					cancel()
					return "", nil, c.Err()
				}
				return acquire(c, account)
			}
			if err := f.sup.Reconcile(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("reconcile = %v", err)
			}
			f.rt.Reap()
			assertUntouched(t, f)
			for _, id := range []string{"job1", "job2"} {
				if j, _ := f.jobs.Get(context.Background(), id); j.State != job.Running || j.ReconcileRestarts != 0 {
					t.Fatalf("%s: %s restarts %d", id, j.State, j.ReconcileRestarts)
				}
			}
		})
	}
}

// A refused job is not killed either when the shutdown comes while a later job
// is being adopted.
func TestReconcileCancelledAfterARefusalKillsNothing(t *testing.T) {
	f := newReconcileFixture(t)
	f.running(t, "job1", adoptSession, 0)
	f.running(t, "job2", otherSession, 0)
	f.cgroupOf(t, "job1")
	f.job = &job.Job{ID: "job1"}
	f.proc(t, 501, "/bin/sleep", "sleep", "100") // refused: no agent
	f.liveAgent(t, "job2", otherSession, 600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acquire, n := f.rt.cfg.Acquire, 0
	f.rt.cfg.Acquire = func(c context.Context, account string) (string, func() error, error) {
		if n++; n == 2 {
			cancel()
			return "", nil, c.Err()
		}
		return acquire(c, account)
	}
	if err := f.sup.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcile = %v", err)
	}
	assertUntouched(t, f)
}

// A release already held when the shutdown comes is not run: it could delete the
// run copy under a live agent.
func TestReconcileCancelledRunsNoHeldRelease(t *testing.T) {
	f := newReconcileFixture(t)
	f.stored(t, "job1", adoptSession, job.SuspendedLimit)
	f.running(t, "job2", otherSession, 0)
	f.liveAgent(t, "job1", adoptSession, 500) // killed: its release is held
	f.liveAgent(t, "job2", otherSession, 600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acquire, n := f.rt.cfg.Acquire, 0
	f.rt.cfg.Acquire = func(c context.Context, account string) (string, func() error, error) {
		if n++; n == 2 {
			cancel()
			return "", nil, c.Err()
		}
		return acquire(c, account)
	}
	if err := f.sup.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcile = %v", err)
	}
	f.rt.Reap()
	ev := f.rec.get()
	if indexOf(ev, "killed:job1") < 0 || indexOf(ev, "killed:job2") >= 0 || indexOf(ev, "release") >= 0 || f.starts() != 0 {
		t.Fatalf("events %v", ev)
	}
}

func TestShutdownKillsNoLeftoverAndRestartsNothing(t *testing.T) {
	f := newReconcileFixture(t)
	f.stored(t, "job1", adoptSession, job.SuspendedLimit)
	f.liveAgent(t, "job1", adoptSession, 500)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.rt.cfg.Acquire = func(c context.Context, _ string) (string, func() error, error) {
		cancel()
		return "", nil, c.Err()
	}
	if err := f.sup.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcile = %v", err)
	}
	j := &job.Job{ID: "job1", Session: adoptSession, Account: "acct-a"}
	if err := f.rt.Restart(ctx, j); !errors.Is(err, context.Canceled) {
		t.Fatalf("restart = %v", err)
	}
	assertUntouched(t, f)
}

// Finding 2: a session whose lock someone else holds (a second daemon) is left
// alone by Reconcile, Tick, Stop and the leftover pass.
func TestSessionHeldElsewhereIsNotKilled(t *testing.T) {
	for _, state := range []job.State{job.Running, job.SuspendedLimit} {
		t.Run(string(state), func(t *testing.T) {
			f := newReconcileFixture(t)
			f.stored(t, "job1", adoptSession, state)
			f.liveAgent(t, "job1", adoptSession, 500)
			lockDir, _, err := f.rt.lockSetup()
			if err != nil {
				t.Fatal(err)
			}
			other, err := acquireFileLock(lockDir, adoptSession)
			if err != nil {
				t.Fatal(err)
			}
			defer other.release()
			if err := f.sup.Reconcile(context.Background()); !errors.Is(err, supervisor.ErrHeldElsewhere) {
				t.Fatalf("reconcile = %v", err)
			}
			j, err := f.jobs.Get(context.Background(), "job1")
			if err != nil || j.State != state {
				t.Fatalf("job %v %v", j, err)
			}
			if state == job.Running {
				if err := f.sup.Tick(context.Background()); !errors.Is(err, ErrBusy) {
					t.Fatalf("tick = %v", err)
				}
			}
			if err := f.rt.Stop(context.Background(), j); !errors.Is(err, supervisor.ErrHeldElsewhere) {
				t.Fatalf("stop = %v", err)
			}
			assertUntouched(t, f)
		})
	}
}

// Finding 3: what is left of a job that is not running is killed at start, its
// run copy held until then.
func TestReconcileKillsLeftoversOfIdleJobs(t *testing.T) {
	for _, state := range []job.State{job.SuspendedLimit, job.WaitingReset, job.Paused, job.Queued, job.Done, job.Failed, job.Cancelled} {
		t.Run(string(state), func(t *testing.T) {
			f := newReconcileFixture(t)
			f.stored(t, "job1", adoptSession, state)
			f.liveAgent(t, "job1", adoptSession, 500)
			if err := f.sup.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			ev := f.rec.get()
			kill, rel := indexOf(ev, "killed:job1"), indexOf(ev, "release")
			if kill < 0 || rel < kill || f.starts() != 0 {
				t.Fatalf("want kill then release, no start: %v", ev)
			}
			if f.lr.accounts[0] != "acct-a" {
				t.Fatalf("lease of %v", f.lr.accounts)
			}
			f.lr.waitReleased(t, 1)
			j, last := f.get(t, "job1")
			if j.State != state || last.Kind != job.EvLeftover || !strings.Contains(last.Detail, "killed") {
				t.Fatalf("job %s event %+v", j.State, last)
			}
		})
	}
}

func TestReconcileLeftoverKillFailureKeepsTheLease(t *testing.T) {
	f := newReconcileFixture(t)
	f.stored(t, "job1", adoptSession, job.WaitingReset)
	f.liveAgent(t, "job1", adoptSession, 500).failWait.Store(true)
	if err := f.sup.Reconcile(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	f.rt.Reap()
	assertLeaseHeld(t, f.lr)
	if _, last := f.get(t, "job1"); last.Kind != job.EvLeftover || !strings.Contains(last.Detail, "could not kill") {
		t.Fatalf("event %+v", last)
	}
}

func TestReconcileCreatesNoCgroupForIdleJobs(t *testing.T) {
	f := newReconcileFixture(t)
	f.stored(t, "job1", adoptSession, job.Done)
	if err := f.sup.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev := f.rec.get(); len(ev) != 0 {
		t.Fatalf("events %v", ev)
	}
}

type recordingPicker struct {
	StaticAccount
	rec *recorder
}

func (p recordingPicker) Pick(ctx context.Context, j *job.Job) (string, bool) {
	p.rec.add("pick")
	return p.StaticAccount.Pick(ctx, j)
}

// Finding 3 (b): a launch kills the leftover and gives its run copy back before
// an account is picked, even when no account is free then.
func TestLaunchKillsLeftoversBeforePick(t *testing.T) {
	for name, account := range map[string]string{"free": "acct-a", "none free": ""} {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.rt.cfg.Accounts = recordingPicker{StaticAccount{Name: account, Dir: f.cfgDir}, f.rec}
			f.liveAgent(t, "job1", adoptSession, 500)
			err := f.rt.Start(context.Background(), &job.Job{ID: "job1", Session: adoptSession, Account: "acct-a"})
			if (account == "") != errors.Is(err, ErrNoAccount) {
				t.Fatalf("start = %v", err)
			}
			ev := f.rec.get()
			kill, rel, pick := indexOf(ev, "killed:job1"), indexOf(ev, "release"), indexOf(ev, "pick")
			if kill < 0 || rel < kill || pick < rel {
				t.Fatalf("want kill, release, pick: %v", ev)
			}
		})
	}
}
