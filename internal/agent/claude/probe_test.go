package claude

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

var t0 = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func ts(h, m, s int) time.Time { return time.Date(2026, 11, 24, h, m, s, 0, time.UTC) }

type env struct {
	t     *testing.T
	dir   string
	main  string
	clk   *clock.Fake
	p     *Probe
	job   *job.Job
	alive bool
	cpu   uint64
	io    uint64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), clk: clock.NewFake(t0), alive: true, job: &job.Job{ID: "job-1", Session: "sess"}}
	e.main = filepath.Join(e.dir, "slug", "sess.jsonl")
	if err := os.MkdirAll(filepath.Dir(e.main), 0o755); err != nil {
		t.Fatal(err)
	}
	e.p = NewProbe(ProbeConfig{
		Locate: func(*job.Job) (string, error) { return e.main, nil },
		Alive:  func(*job.Job) (bool, error) { return e.alive, nil },
		Stats:  func(*job.Job) (uint64, uint64, error) { return e.cpu, e.io, nil },
		Clock:  e.clk,
		// the session store is e.dir: reads go through os.Root below it
		StoreRoot: e.dir,
	})
	return e
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func appendTo(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
}

func (e *env) add(names ...string) {
	for _, n := range names {
		appendTo(e.t, e.main, fixture(e.t, n))
	}
}

func (e *env) subPath(id string) string {
	return filepath.Join(e.dir, "slug", "sess", "subagents", "agent-"+id+".jsonl")
}

func (e *env) addSub(id, name string) { appendTo(e.t, e.subPath(id), fixture(e.t, name)) }

func (e *env) observe() supervisor.Observation {
	e.t.Helper()
	got, err := e.p.Observe(context.Background(), e.job)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func TestIncrementalReadAcrossAppends(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	if o := e.observe(); !o.LastProgress.IsZero() || !o.ProcessAlive { // a prompt alone
		t.Fatalf("step1: %+v", o)
	}
	e.add("assistant1.jsonl")
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("step2: %+v", o)
	}
	// Only appended bytes are read: the stored offset equals the file size.
	st := e.p.jobs["job-1"].files[e.main]
	info, _ := os.Stat(e.main)
	if st.off != info.Size() {
		t.Fatalf("offset %d, size %d", st.off, info.Size())
	}
	e.add("assistant2.jsonl")
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 2, 0)) {
		t.Fatalf("step3: %+v", o)
	}
}

func TestPartialLastLineNotConsumed(t *testing.T) {
	e := newEnv(t)
	line := fixture(t, "assistant1.jsonl")
	appendTo(t, e.main, line[:40])
	want := e.fileMtime()
	if o := e.observe(); !o.LastProgress.Equal(want) {
		t.Fatalf("partial line must not give progress, got %v", o.LastProgress)
	}
	if off := e.p.jobs["job-1"].files[e.main].off; off != 0 {
		t.Fatalf("partial line consumed, offset %d", off)
	}
	appendTo(t, e.main, line[40:])
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("after completion: %+v", o)
	}
}

// fileMtime returns the transcript's write time, which it first moves before the
// fake clock's now (a later one would be clamped).
func (e *env) fileMtime() time.Time {
	past := ts(9, 0, 0)
	if err := os.Chtimes(e.main, past, past); err != nil {
		e.t.Fatal(err)
	}
	info, err := os.Stat(e.main)
	if err != nil {
		e.t.Fatal(err)
	}
	return info.ModTime()
}

func TestTruncationAndRotationReset(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl", "assistant1.jsonl", "assistant2.jsonl")
	e.observe()
	// Truncate to a shorter file: size shrinks below the offset.
	if err := os.WriteFile(e.main, fixture(t, "assistant1.jsonl"), 0o644); err != nil {
		t.Fatal(err)
	}
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("after truncation: %v", o.LastProgress)
	}
	// Rotation: new inode with longer content than the old offset.
	// The replacement is created while the old file still exists, so the inode differs.
	repl := e.main + ".new"
	appendTo(t, repl, fixture(t, "noise.jsonl"))
	for i := 0; i < 3; i++ {
		appendTo(t, repl, fixture(t, "assistant1.jsonl"))
	}
	if err := os.Rename(repl, e.main); err != nil {
		t.Fatal(err)
	}
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("after rotation: %v", o.LastProgress)
	}
}

func TestNoiseIgnoredForProgress(t *testing.T) {
	e := newEnv(t)
	e.add("assistant1.jsonl", "noise.jsonl")
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("noise counted as progress: %v", o.LastProgress)
	}
}

func TestMtimeFallbackWithoutTimestamps(t *testing.T) {
	e := newEnv(t)
	e.add("noise.jsonl")
	want := e.fileMtime()
	if o := e.observe(); !o.LastProgress.Equal(want) {
		t.Fatalf("got %v want mtime %v", o.LastProgress, want)
	}
}

func TestLimitWithResetsAt(t *testing.T) {
	for _, tc := range []struct {
		name, fixture string
		reset         int64
	}{
		{"quotaLimits", "limit_resets.jsonl", 1795600000},
		{"rate_limit_info", "limit_params.jsonl", 1795700000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.add("user1.jsonl", tc.fixture)
			o := e.observe()
			if !o.LimitHit || !o.ResetAt.Equal(time.Unix(tc.reset, 0)) {
				t.Fatalf("%+v", o)
			}
		})
	}
}

func limitTextLine(at time.Time, text string) []byte {
	return []byte(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"isApiErrorMessage":true,"error":"rate_limit","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":%q}]}}`+"\n",
		at.Format(time.RFC3339), text))
}

func TestLimitTextFallback(t *testing.T) {
	at := ts(10, 10, 0)
	for _, tc := range []struct {
		text string
		want time.Time
	}{
		{"You've hit your 5-hour limit · resets 6:40am (UTC)", time.Date(2026, 11, 25, 6, 40, 0, 0, time.UTC)},
		{"You've hit your limit · resets 3pm (UTC)", ts(15, 0, 0)},
		{"You've hit your limit · resets 12am (UTC)", time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)},
		{"You've hit your weekly limit · resets 12pm (UTC)", ts(12, 0, 0)},
		{"You've hit your weekly limit · resets Nov 27, 6am (UTC)", time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)},
		{"You've hit your limit · resets 10:10am (UTC)", time.Date(2026, 11, 25, 10, 10, 0, 0, time.UTC)}, // not strictly after → next day
		// Far-out resets are capped at now+MaxTranscriptReset (the job wrote the line).
		{"You've hit your weekly limit · resets Nov 1, 6am (UTC)", t0.Add(MaxTranscriptReset)},
	} {
		t.Run(tc.text, func(t *testing.T) {
			e := newEnv(t)
			appendTo(t, e.main, limitTextLine(at, tc.text))
			o := e.observe()
			if !o.LimitHit || !o.ResetAt.Equal(tc.want) {
				t.Fatalf("hit=%v reset=%v want %v", o.LimitHit, o.ResetAt, tc.want)
			}
		})
	}
	t.Run("unparseable text", func(t *testing.T) {
		e := newEnv(t)
		appendTo(t, e.main, limitTextLine(at, "You've hit your limit"))
		if o := e.observe(); !o.LimitHit || !o.ResetAt.IsZero() {
			t.Fatalf("%+v", o)
		}
	})
}

func TestLimitClearedByLaterAnswer(t *testing.T) {
	e := newEnv(t)
	e.add("limit_resets.jsonl")
	if !e.observe().LimitHit {
		t.Fatal("limit not seen")
	}
	e.add("assistant2.jsonl")
	if o := e.observe(); o.LimitHit || !o.ResetAt.IsZero() {
		t.Fatalf("limit not cleared: %+v", o)
	}
}

func TestSubagentProgressCounted(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	e.addSub("a1", "sub_assistant.jsonl")
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 20, 0)) {
		t.Fatalf("sub-agent progress ignored: %v", o.LastProgress)
	}
}

func TestSubagentLimitIsNotJobLimit(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl", "assistant1.jsonl")
	e.addSub("a1", "sub_assistant.jsonl")
	e.addSub("a1", "sub_limit.jsonl")
	appendTo(t, filepath.Join(filepath.Dir(e.subPath("a1")), "agent-a1.meta.json"), fixture(t, "sub.meta.json"))
	o := e.observe()
	if o.LimitHit {
		t.Fatal("sub-agent limit must not set LimitHit")
	}
	got := e.p.EndedSubagents("job-1")
	want := []SubagentEnd{{AgentID: "a1", ToolUseID: "toolu_parent_9", Reason: "usage_limit"}}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %+v", got)
	}
	// A healthy sub-agent is not listed.
	e.addSub("a2", "sub_assistant.jsonl")
	e.observe()
	if got := e.p.EndedSubagents("job-1"); len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestToolRunning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   []string
		running bool
	}{
		{"dangling tool_use", []string{"user1.jsonl", "tool_use.jsonl"}, true},
		{"with result", []string{"tool_use.jsonl", "tool_result.jsonl"}, false},
		{"interrupted synthetic result", []string{"tool_use.jsonl", "tool_interrupted.jsonl"}, false},
		{"no tools", []string{"user1.jsonl", "assistant1.jsonl"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.add(tc.files...)
			o := e.observe()
			if o.ToolRunning != tc.running {
				t.Fatalf("ToolRunning=%v", o.ToolRunning)
			}
			if tc.running && !o.ToolStartedAt.Equal(ts(10, 5, 0)) {
				t.Fatalf("ToolStartedAt=%v", o.ToolStartedAt)
			}
		})
	}
}

func TestToolResultArrivesInLaterObservation(t *testing.T) {
	e := newEnv(t)
	e.add("tool_use.jsonl")
	if !e.observe().ToolRunning {
		t.Fatal("expected running")
	}
	e.add("tool_result.jsonl")
	if e.observe().ToolRunning {
		t.Fatal("expected finished")
	}
}

func TestBusyFromStatsDeltas(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	if e.observe().Busy {
		t.Fatal("first observation must not be busy")
	}
	step := func(cpu, io uint64) bool {
		e.clk.Advance(10 * time.Second)
		e.cpu += cpu
		e.io += io
		return e.observe().Busy
	}
	if step(0, 0) {
		t.Fatal("idle")
	}
	if step(100_000, 0) { // 1% of one CPU
		t.Fatal("1% cpu is below the threshold")
	}
	if !step(1_000_000, 0) { // 10%
		t.Fatal("10% cpu should be busy")
	}
	if !step(0, 4096) {
		t.Fatal("io growth should be busy")
	}
	// Counter reset (cgroup recreated after a restart) is a new baseline, not busy.
	e.cpu, e.io = 0, 0
	e.clk.Advance(10 * time.Second)
	if e.observe().Busy {
		t.Fatal("counter reset must not be busy")
	}
}

func TestMissingTranscript(t *testing.T) {
	e := newEnv(t)
	e.p.cfg.Locate = func(*job.Job) (string, error) { return "", fmt.Errorf("locate: %w", fs.ErrNotExist) }
	o := e.observe()
	if !o.ProcessAlive || !o.LastProgress.IsZero() || o.LimitHit || o.ToolRunning {
		t.Fatalf("%+v", o)
	}
	// Path returned but file not yet created.
	e.p.cfg.Locate = func(*job.Job) (string, error) { return e.main, nil }
	e.alive = false
	if o := e.observe(); o.ProcessAlive || !o.LastProgress.IsZero() {
		t.Fatalf("%+v", o)
	}
}

func TestWaitingOnChildAndForget(t *testing.T) {
	e := newEnv(t)
	e.add("assistant1.jsonl")
	waiting := true
	e.p.cfg.WaitingOnChild = func(*job.Job) bool { return waiting }
	if !e.observe().WaitingOnChild {
		t.Fatal("WaitingOnChild not passed through")
	}
	e.p.Forget("job-1")
	if _, ok := e.p.jobs["job-1"]; ok {
		t.Fatal("state not dropped")
	}
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) { // re-reads from scratch
		t.Fatalf("%v", o.LastProgress)
	}
}

func TestLargeBacklogTailAndOversizeLine(t *testing.T) {
	e := newEnv(t)
	e.p.cfg.MaxTail = 512
	var big []byte
	for i := 0; i < 20; i++ {
		big = append(big, fixture(t, "user1.jsonl")...)
	}
	big = append(big, fixture(t, "assistant1.jsonl")...)
	appendTo(t, e.main, big)
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Fatalf("tail read lost the newest entry: %v", o.LastProgress)
	}
	// A single line longer than MaxTail is skipped, later lines still parse.
	pad := make([]byte, 2000)
	for i := range pad {
		pad[i] = 'x'
	}
	appendTo(t, e.main, append(append([]byte(`{"type":"user","timestamp":"2026-11-24T10:50:00Z","pad":"`), pad...), []byte("\"}\n")...))
	e.add("assistant2.jsonl")
	if o := e.observe(); !o.LastProgress.Equal(ts(10, 2, 0)) {
		t.Fatalf("after oversize line: %v", o.LastProgress)
	}
}

func TestConcurrentObserve(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for k := 0; k < 20; k++ {
				_, _ = e.p.Observe(context.Background(), &job.Job{ID: "job-1"})
				e.p.EndedSubagents("job-1")
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
