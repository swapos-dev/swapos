package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// quietRuntime does nothing and remembers what it was asked to do.
type quietRuntime struct{ calls []string }

func (r *quietRuntime) rec(op string, j *job.Job) error {
	r.calls = append(r.calls, op+":"+j.ID)
	return nil
}
func (r *quietRuntime) Start(_ context.Context, j *job.Job) error   { return r.rec("start", j) }
func (r *quietRuntime) Nudge(_ context.Context, j *job.Job) error   { return r.rec("nudge", j) }
func (r *quietRuntime) Restart(_ context.Context, j *job.Job) error { return r.rec("restart", j) }
func (r *quietRuntime) Handoff(_ context.Context, j *job.Job) error { return r.rec("handoff", j) }
func (r *quietRuntime) Stop(_ context.Context, j *job.Job) error    { return r.rec("stop", j) }
func (r *quietRuntime) CanResume(context.Context, *job.Job) bool    { return false }

type quietNotifier struct{}

func (quietNotifier) Notify(context.Context, string, job.Event) error { return nil }

// With the daemon's "waiting on a child" input, a quiet parent is not stalled
// while a child is unfinished nor just after it finished; max_runtime still
// applies, and a job without children stalls as before.
func TestQuietParentIsNotStalled(t *testing.T) {
	ctx := context.Background()
	st, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	save := func(j *job.Job) {
		t.Helper()
		if err := st.Save(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	running := func(id, parent string) *job.Job {
		return &job.Job{ID: id, ParentID: parent, State: job.Running, CreatedAt: start, StartedAt: start, LastProgress: start}
	}
	save(running("parent", ""))
	long := running("short-stall", "")
	long.StallAfter = time.Minute
	save(long)
	save(running("alone", ""))
	// Children: unfinished ones in two states (they have no process to observe).
	save(&job.Job{ID: "kid", ParentID: "parent", State: job.Paused, CreatedAt: start})
	save(&job.Job{ID: "kid2", ParentID: "short-stall", State: job.Paused, CreatedAt: start})

	rt := &quietRuntime{}
	probe := claude.NewProbe(claude.ProbeConfig{
		Locate:         func(*job.Job) (string, error) { return "", os.ErrNotExist },
		Alive:          func(*job.Job) (bool, error) { return true, nil },
		Clock:          clk,
		WaitingOnChild: waitingOnChild(st, clk, 10*time.Minute, slog.New(slog.DiscardHandler)),
	})
	sc := supervisor.DefaultConfig()
	sc.StallAfter, sc.MaxRuntime = 10*time.Minute, 2*time.Hour
	sup := supervisor.New(sc, st, clk, probe, rt, quietNotifier{})
	tick := func(after time.Duration) {
		t.Helper()
		clk.Advance(after)
		if err := sup.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id string, want job.State) {
		t.Helper()
		j, err := st.Get(ctx, id)
		if err != nil || j.State != want {
			t.Errorf("at %s: %s is %v (%v), want %s", clk.Now().Sub(start), id, j.State, err, want)
		}
	}

	tick(30 * time.Minute)
	state("parent", job.Running)
	state("short-stall", job.Running)
	state("alone", job.Stalled)
	if got := strings.Join(rt.calls, " "); got != "nudge:alone" {
		t.Errorf("calls %q", got)
	}

	// The children finish: each parent keeps one stall_after of grace, its own.
	for _, id := range []string{"kid", "kid2"} {
		j, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		j.State, j.FinishedAt = job.Done, clk.Now()
		save(j)
	}
	rt.calls = nil
	tick(30 * time.Second)
	state("parent", job.Running)
	state("short-stall", job.Running)
	tick(time.Minute)
	state("parent", job.Running)
	state("short-stall", job.Stalled)
	tick(10 * time.Minute)
	state("parent", job.Stalled)

	// max_runtime applies to a waiting parent.
	save(running("waiter", ""))
	save(&job.Job{ID: "kid3", ParentID: "waiter", State: job.Paused, CreatedAt: start})
	tick(2 * time.Hour)
	state("waiter", job.Failed)
	if j, err := st.Get(ctx, "waiter"); err != nil || !strings.Contains(j.Reason, "max runtime") {
		t.Errorf("waiter: %+v %v", j, err)
	}
}

// The daemon wires that input into its probe. A parent and a childless job run
// quietly past stall_after: only the childless one is taken for stalled and
// nudged.
func TestDaemonDoesNotStallAParent(t *testing.T) {
	for _, withChild := range []bool{true, false} {
		r := startWith(t, 0, func(cfg *Config, work string) {
			cfg.Account = Account{Name: "acct", ConfigDir: filepath.Join(work, "claude-config")}
			if err := os.WriteFile(cfg.ClaudeBinary, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		})
		submit := func(id, parent, stall string) {
			t.Helper()
			_, err := r.client.Submit(context.Background(), api.SubmitRequest{ID: id, ParentID: parent, StallAfter: stall,
				Spec: job.RunSpec{Dir: t.TempDir(), Prompt: "go"}})
			if err != nil {
				t.Fatal(err)
			}
		}
		submit("parent", "", "300ms")
		if withChild {
			submit("child", "parent", "1h")
		}
		r.waitState(t, "parent", "running")
		// The nudge counter never goes back, whatever state the job is in by now.
		stalled := func() bool {
			v, err := r.client.Get(context.Background(), "parent")
			if err != nil {
				t.Fatal(err)
			}
			return v.Nudges > 0
		}
		deadline := time.Now().Add(1500 * time.Millisecond)
		if !withChild {
			deadline = time.Now().Add(10 * time.Second)
		}
		for !stalled() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := stalled(); got == withChild {
			t.Errorf("child %v: stall handling ran: %v\n%s", withChild, got, r.logs)
		}
		for _, id := range []string{"child", "parent"} {
			if id == "child" && !withChild {
				continue
			}
			if _, err := r.client.Kill(context.Background(), id, "test done"); err != nil {
				// A childless job may have used up its restarts already.
				if v, gerr := r.client.Get(context.Background(), id); gerr != nil || v.State != string(job.Failed) {
					t.Error(err)
				}
			}
		}
		r.shutdown(t)
	}
}
