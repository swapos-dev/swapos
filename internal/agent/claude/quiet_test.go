package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// quietSup runs a supervisor over the probe of e, with a job that has been
// running since the fixtures' time, as after a daemon restart.
func quietSup(t *testing.T, e *env) (*supervisor.Supervisor, *rtFixture, *job.Store) {
	t.Helper()
	f := newFixture(t)
	st, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	start := ts(10, 0, 0)
	j := &job.Job{ID: "job-1", Session: "11111111-2222-4333-8444-555555555555", State: job.Running,
		CreatedAt: start, StartedAt: start, LastProgress: start}
	if err := st.Save(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return supervisor.New(supervisor.DefaultConfig(), st, e.clk, e.p, f.rt, nil), f, st
}

func tickAt(t *testing.T, e *env, sup *supervisor.Supervisor, at time.Time) {
	t.Helper()
	e.clk.Advance(at.Sub(e.clk.Now()))
	if err := sup.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// An adopted agent in a long tool call is not nudged on the first tick, when the
// probe has nothing to compare its counters with, nor later while the call is
// within tool_timeout, however idle it looks.
func TestAdoptedAgentInALongToolIsNotNudged(t *testing.T) {
	for name, stats := range map[string]func(*job.Job) (uint64, uint64, error){
		"idle counters":   func(*job.Job) (uint64, uint64, error) { return 5, 5, nil },
		"no statistics":   noopRuntimeStats,
		"stats not wired": nil,
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			e := newEnv(t)
			e.p.cfg.Stats = stats
			sup, f, _ := quietSup(t, e)
			e.add("tool_use.jsonl") // pending since 10:05
			tickAt(t, e, sup, ts(10, 20, 0))
			tickAt(t, e, sup, ts(10, 34, 0))
			if n := len(f.starter.specs); n != 0 {
				t.Fatalf("nudged: %d launches", n)
			}
			tickAt(t, e, sup, ts(10, 36, 0)) // past tool_timeout
			if n := len(f.starter.specs); n != 1 {
				t.Fatalf("a hung tool must be nudged: %d launches", n)
			}
		})
	}
}

func noopRuntimeStats(*job.Job) (uint64, uint64, error) {
	return noopGroup{}.Stats()
}

func TestActivityUnknownUnavailableAndMeasured(t *testing.T) {
	e := newEnv(t)
	e.add("assistant1.jsonl")
	if o := e.observe(); o.Busy || !o.ActivityPending {
		t.Fatalf("first sample: %+v", o)
	}
	e.clk.Advance(time.Minute)
	if o := e.observe(); o.Busy || o.ActivityPending {
		t.Fatalf("second sample: %+v", o)
	}
	if _, _, err := noopRuntimeStats(nil); !errors.Is(err, ErrNoStats) {
		t.Fatalf("without cgroups: %v", err)
	}
	e.p.cfg.Stats = noopRuntimeStats
	e.p.Forget(e.job.ID)
	for range 2 {
		if o := e.observe(); o.Busy || o.ActivityPending {
			t.Fatalf("unavailable: %+v", o)
		}
		e.clk.Advance(time.Minute)
	}
}

// Times from the future are read as "now": they cannot postpone a stall.
func TestFutureTimesAreClamped(t *testing.T) {
	e := newEnv(t)
	far := t0.Add(1000 * time.Hour).Format(time.RFC3339)
	appendTo(t, e.main, []byte(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"model":"m","content":[{"type":"tool_use","id":"toolu_f"}]}}`+"\n", far)))
	o := e.observe()
	if !o.LastProgress.Equal(t0) || !o.ToolStartedAt.Equal(t0) {
		t.Fatalf("progress %v, tool start %v, want %v", o.LastProgress, o.ToolStartedAt, t0)
	}
	e.clk.Advance(time.Hour)
	if o := e.observe(); !o.LastProgress.Equal(t0) || !o.ToolStartedAt.Equal(t0) {
		t.Fatalf("moved with the clock: %v %v", o.LastProgress, o.ToolStartedAt)
	}

	// The same for the write time that stands in for a transcript without entries.
	m := newEnv(t)
	m.add("noise.jsonl")
	future := t0.Add(1000 * time.Hour)
	if err := os.Chtimes(m.main, future, future); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if o := m.observe(); !o.LastProgress.Equal(t0) {
			t.Fatalf("mtime: %v", o.LastProgress)
		}
		m.clk.Advance(time.Hour)
	}
}

// gone reports whether pid no longer runs (a zombie counts as gone).
func gone(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	_, rest, ok := strings.Cut(string(b), ") ")
	return ok && (strings.HasPrefix(rest, "Z") || strings.HasPrefix(rest, "X"))
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Without cgroups the agent's process group dies with it, before the account
// lease is given back: after a nudge, and when the agent exits by itself.
func TestNoCgroupsKillsTheProcessGroupBeforeTheLeaseIsReleased(t *testing.T) {
	for name, tail := range map[string]string{"killed": "exec sleep 60", "exits": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			pids := filepath.Join(dir, "pids")
			script := filepath.Join(dir, "claude")
			body := "#!/bin/sh\nsleep 60 &\necho $! >> '" + pids + "'\n" + tail + "\n"
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			children := func() []int {
				b, _ := os.ReadFile(pids)
				var out []int
				for _, s := range strings.Fields(string(b)) {
					n, _ := strconv.Atoi(s)
					out = append(out, n)
				}
				return out
			}
			released := make(chan bool, 4) // whether the first child was gone then
			cfg, work := t.TempDir(), t.TempDir()
			rt := NewRuntime(RuntimeConfig{
				Binary:   script,
				Specs:    func(string) (RunSpec, error) { return RunSpec{Dir: work, Prompt: "p"}, nil },
				Accounts: StaticAccount{Name: "a", Dir: cfg},
				Cgroups:  NoopCgroups{},
				Store:    t.TempDir(),
				Logs:     t.TempDir(),
				Acquire: func(context.Context, string) (string, func() error, error) {
					return cfg, func() error {
						c := children()
						// SIGKILL is sent before the release; delivery takes a moment.
						ok := len(c) > 0
						for i := 0; ok && !gone(c[0]); i++ {
							ok = i < 100
							time.Sleep(time.Millisecond)
						}
						released <- ok
						return nil
					}, nil
				},
			})
			j := &job.Job{ID: "pg1"}
			if err := rt.Start(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "child started", func() bool { return len(children()) == 1 })
			if tail != "exit 0" {
				if err := rt.Nudge(context.Background(), j); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case ok := <-released:
				if !ok {
					t.Fatal("the lease was released while a child of the agent ran")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("lease not released")
			}
			if err := rt.Stop(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "all children gone", func() bool {
				for _, p := range children() {
					if !gone(p) {
						return false
					}
				}
				return true
			})
		})
	}
}
