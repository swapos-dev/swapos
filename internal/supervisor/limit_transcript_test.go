package supervisor_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type countingRuntime struct {
	supervisor.Runtime
	starts, stops int
}

func (r *countingRuntime) Start(context.Context, *job.Job) error { r.starts++; return nil }
func (r *countingRuntime) Stop(context.Context, *job.Job) error  { r.stops++; return nil }
func (r *countingRuntime) CanResume(context.Context, *job.Job) bool {
	return false
}

// A job writes its own limit entry: however far out the reset it claims, it
// parks the job for at most claude.MaxTranscriptReset.
func TestTranscriptResetTimeIsBounded(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := clock.NewFake(time.Unix(1_800_000_000, 0).UTC())
	transcript := filepath.Join(dir, "s.jsonl")
	probe := claude.NewProbe(claude.ProbeConfig{
		Clock:  clk,
		Locate: func(*job.Job) (string, error) { return transcript, nil },
		Alive:  func(*job.Job) (bool, error) { return true, nil },
	})
	rt := &countingRuntime{}
	sup := supervisor.New(supervisor.DefaultConfig(), st, clk, probe, rt, nil)
	if _, err := sup.Submit(ctx, supervisor.Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	tick := func(d time.Duration) *job.Job {
		t.Helper()
		clk.Advance(d)
		if err := sup.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		j, err := st.Get(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	tick(0)
	line := `{"type":"assistant","isApiErrorMessage":true,"error":"rate_limit","quotaLimits":{"resetsAt":9999999999},"message":{"model":"<synthetic>","content":[]}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	j := tick(time.Minute)
	limit := clk.Now().Add(claude.MaxTranscriptReset)
	if j.State != job.SuspendedLimit || !j.ResetAt.Equal(limit) || rt.stops != 1 {
		t.Fatalf("%s, reset %s (want %s), %d stops", j.State, j.ResetAt, limit, rt.stops)
	}
	tick(time.Minute)
	if j = tick(claude.MaxTranscriptReset + time.Hour); j.State != job.Running || rt.starts != 2 {
		t.Fatalf("%s after the bounded reset, %d starts", j.State, rt.starts)
	}
}
