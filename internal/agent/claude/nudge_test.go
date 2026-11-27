package claude

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// resumeLines is what a resumed run records before the agent has done anything:
// metadata, the placeholder for the call that was cut off, the meta and
// synthetic pair that closes the old turn, and the prompt it was started with.
func resumeLines(t *testing.T, at time.Time, call, prompt string) []byte {
	t.Helper()
	stamp := at.Format(time.RFC3339Nano)
	msg := func(typ string, extra map[string]any, message map[string]any) map[string]any {
		m := map[string]any{"type": typ, "timestamp": stamp, "message": message}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	text := func(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }
	lines := []map[string]any{
		{"type": "queue-operation", "operation": "enqueue", "timestamp": stamp},
		{"type": "system", "subtype": "init", "timestamp": stamp},
		msg("user", nil, map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": call,
			"is_error": true, "content": "[Tool call interrupted: the session ended before this call's result was recorded]"}}}),
		msg("user", nil, map[string]any{"role": "user", "content": text("[Request interrupted by user]")}),
		msg("user", map[string]any{"isMeta": true}, map[string]any{"role": "user", "content": "Continue from where you left off."}),
		msg("assistant", nil, map[string]any{"role": "assistant", "model": "<synthetic>", "content": text("No response requested.")}),
		msg("assistant", map[string]any{"isApiErrorMessage": true}, map[string]any{"role": "assistant", "model": "<synthetic>", "content": text("API Error: 500")}),
		msg("user", nil, map[string]any{"role": "user", "content": prompt}),
		msg("user", nil, map[string]any{"role": "user", "content": text(prompt)}),
		{"type": "attachment", "timestamp": stamp, "attachment": map[string]any{"kind": "x"}},
	}
	var b []byte
	for _, l := range lines {
		j, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		b = append(append(b, j...), '\n')
	}
	return b
}

func TestResumeEntriesAreNotProgress(t *testing.T) {
	e := newEnv(t)
	e.add("assistant1.jsonl", "tool_use.jsonl")
	before := e.observe().LastProgress
	appendTo(t, e.main, resumeLines(t, ts(11, 0, 0), "toolu_test_1", NudgePrompt))
	if o := e.observe(); !o.LastProgress.Equal(before) {
		t.Fatalf("a resume counted as progress: %v → %v", before, o.LastProgress)
	}
	// A transcript holding only such entries gives no progress either (no
	// fallback to the file's write time).
	fresh := newEnv(t)
	appendTo(t, fresh.main, resumeLines(t, ts(11, 0, 0), "toolu_x", NudgePrompt))
	if o := fresh.observe(); !o.LastProgress.IsZero() {
		t.Fatalf("progress %v", o.LastProgress)
	}
	// A real tool result and a real answer are progress.
	e.add("tool_result.jsonl")
	if o := e.observe(); !o.LastProgress.After(before) {
		t.Fatalf("a tool result is progress: %v", o.LastProgress)
	}
}

// Supervisor, runtime and probe together: an agent that hangs without ever
// working writes only what each launch records. It must be nudged once per
// restart cycle and fail after a fixed number of launches.
func TestSilentJobFailsAfterBoundedLaunches(t *testing.T) {
	f, lr := leaseFixture(t)
	ctx := context.Background()
	clk := clock.NewFake(ts(12, 0, 0))
	st, err := job.Open(t.TempDir() + "/jobs.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	probe := NewProbe(ProbeConfig{
		Locate:    f.rt.Transcript,
		Alive:     func(j *job.Job) (bool, error) { return f.rt.Alive(j), nil },
		Clock:     clk,
		StoreRoot: f.store,
	})
	sup := supervisor.New(supervisor.DefaultConfig(), st, clk, probe, f.rt, nil)
	if _, err := sup.Submit(ctx, supervisor.Spec{ID: "quiet"}); err != nil {
		t.Fatal(err)
	}
	launches := 0
	var prompts []string
	var j *job.Job
	for i := 0; i < 200; i++ {
		if err := sup.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if j, err = st.Get(ctx, "quiet"); err != nil {
			t.Fatal(err)
		}
		if j.State == job.Failed {
			break
		}
		if n := len(f.starter.specs); n > launches {
			launches = n
			sp, p := f.starter.last()
			prompts = append(prompts, sp.Args[len(sp.Args)-1])
			lr.pf.groups["quiet"].onKill = p.finish
			path, err := f.rt.Transcript(j)
			if err != nil {
				t.Fatal(err)
			}
			appendTo(t, path, resumeLines(t, clk.Now().Add(time.Second), "toolu_x", prompts[n-1]))
		}
		clk.Advance(time.Minute)
	}
	if j.State != job.Failed || j.Restarts != 3 || j.Nudges != 4 {
		t.Fatalf("state %s, restarts %d, nudges %d (%s)", j.State, j.Restarts, j.Nudges, j.Reason)
	}
	// The first launch, then nudge and restart three times, then the last nudge.
	if len(f.starter.specs) != 8 {
		t.Fatalf("launches = %d", len(f.starter.specs))
	}
	for i, p := range prompts {
		if nudge := i%2 == 1; (p == NudgePrompt) != nudge {
			t.Errorf("launch %d: prompt %q, nudge %v", i, p, nudge)
		}
	}
	events, err := st.Events(ctx, "quiet")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if strings.Contains(e.Detail, "running: progress after nudge") {
			t.Errorf("the nudge's own entries counted as progress: %s", e.Detail)
		}
	}
	lr.waitReleased(t, 8)
}
