package claude

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

func TestBuildHandoffGolden(t *testing.T) {
	got, err := BuildHandoff("testdata/handoff_transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/handoff_golden.md")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("handoff differs from golden:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if strings.Contains(got, "sub-agent chatter") || strings.Contains(got, "secret_side") {
		t.Fatal("sidechain content leaked into the handoff")
	}
}

func TestBuildHandoffCaps(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"type":"user","message":{"role":"user","content":"` + strings.Repeat("t", 9000) + `"}}` + "\n")
	for i := 0; i < 20; i++ {
		sb.WriteString(`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","id":"x","name":"Bash","input":{"command":"cmd` +
			string(rune('a'+i)) + strings.Repeat("c", 400) + `"}},{"type":"text","text":"` + strings.Repeat("n", 3000) + `"}]}}` + "\n")
	}
	got, err := BuildHandoff(writeTranscript(t, sb.String()))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, "\n- `cmd"); n != 15 {
		t.Errorf("commands = %d, want 15", n)
	}
	if strings.Contains(got, "`cmda") || !strings.Contains(got, "`cmdt") {
		t.Error("must keep the LAST 15 commands")
	}
	if n := strings.Count(got, "\n1. ") + strings.Count(got, "\n5. "); n != 2 || strings.Contains(got, "\n6. ") {
		t.Errorf("want exactly 5 notes, got:\n%.300s", got)
	}
	if strings.Contains(got, strings.Repeat("t", 4200)) || strings.Contains(got, strings.Repeat("n", 1100)) {
		t.Error("task or note not capped")
	}
}

func TestBuildHandoffMissingFile(t *testing.T) {
	if _, err := BuildHandoff(filepath.Join(t.TempDir(), "none.jsonl")); err == nil {
		t.Fatal("want error")
	}
}

// handoffFixture starts a job and makes its process die on cgroup kill.
func handoffFixture(t *testing.T) (*rtFixture, *job.Job, string) {
	t.Helper()
	f := newFixture(t)
	j := &job.Job{ID: "job-h"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	old := j.Session
	_, p := f.starter.last()
	f.cgs.groups["job-h"].populated = true
	go func() {
		for {
			if contains(f.rec.get(), "kill") {
				p.finish()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	tr, err := f.rt.Transcript(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(tr), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("testdata/handoff_transcript.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, src, 0o600); err != nil {
		t.Fatal(err)
	}
	return f, j, old
}

func TestHandoffUsesAgentFile(t *testing.T) {
	f, j, old := handoffFixture(t)
	hf := filepath.Join(t.TempDir(), "h.md")
	if err := os.WriteFile(hf, []byte("## Goal\nship it\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.rt.cfg.HandoffFile = func(s string) (string, error) {
		if s != old {
			t.Errorf("HandoffFile asked for %q, want old session %q", s, old)
		}
		return hf, nil
	}
	f.rt.cfg.HandoffEnricher = func(_ context.Context, _ *job.Job, h string) (string, error) {
		if !strings.Contains(h, "ship it") {
			t.Errorf("enricher got %q", h)
		}
		return "Memory hits: none", nil
	}
	if err := f.rt.Handoff(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Session == old || !uuidRe.MatchString(j.Session) {
		t.Fatalf("session = %q (old %q)", j.Session, old)
	}
	sp, p := f.starter.last()
	defer p.finish()
	if sp.Args[2] != "--session-id" || sp.Args[3] != j.Session {
		t.Errorf("not a new session: %q", sp.Args)
	}
	prompt := sp.Args[len(sp.Args)-1]
	wantHead := "You are continuing a task in a fresh session (SwapOS context handoff from session " + old + ")."
	if !strings.HasPrefix(prompt, wantHead) || !strings.Contains(prompt, "## Goal\nship it") ||
		!strings.HasSuffix(prompt, "Memory hits: none") || strings.Contains(prompt, "generated from the transcript") {
		t.Errorf("bad brief:\n%s", prompt)
	}
	if sp.Args[len(sp.Args)-2] != "--" {
		t.Errorf("prompt not after --: %q", sp.Args)
	}
	ev := f.rec.get()
	if i, k := indexOf(ev, "kill"), lastIndexOf(ev, "start"); i < 0 || k < i {
		t.Errorf("kill must precede the new start: %v", ev)
	}
}

func TestHandoffFallsBackToTranscript(t *testing.T) {
	for name, file := range map[string]func(t *testing.T) string{
		"missing": func(t *testing.T) string { return filepath.Join(t.TempDir(), "none.md") },
		"empty": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "e.md")
			if err := os.WriteFile(p, []byte("  \n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, j, old := handoffFixture(t)
			path := file(t)
			f.rt.cfg.HandoffFile = func(string) (string, error) { return path, nil }
			if err := f.rt.Handoff(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			sp, p := f.starter.last()
			defer p.finish()
			want, _ := os.ReadFile("testdata/handoff_golden.md")
			prompt := sp.Args[len(sp.Args)-1]
			if !strings.Contains(prompt, "session "+old+")") || !strings.HasSuffix(prompt, string(want)) {
				t.Errorf("fallback brief wrong:\n%s", prompt)
			}
		})
	}
}

func TestHandoffCapsAgentFile(t *testing.T) {
	f, j, _ := handoffFixture(t)
	hf := filepath.Join(t.TempDir(), "big.md")
	if err := os.WriteFile(hf, []byte(strings.Repeat("a", 40<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.rt.cfg.HandoffFile = func(string) (string, error) { return hf, nil }
	if err := f.rt.Handoff(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	sp, p := f.starter.last()
	defer p.finish()
	prompt := sp.Args[len(sp.Args)-1]
	if !strings.Contains(prompt, strings.Repeat("a", 32<<10)) || strings.Contains(prompt, strings.Repeat("a", 32<<10+1)) ||
		!strings.Contains(prompt, "[handoff truncated at 32 KiB]") {
		t.Errorf("agent file not capped (len %d)", len(prompt))
	}
}

func TestHandoffFailureKeepsOldSession(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job-x", Session: "11111111-2222-4333-8444-555555555555"}
	// No transcript on disk and no handoff file: the fallback cannot be built.
	if err := f.rt.Handoff(context.Background(), j); err == nil {
		t.Fatal("want error")
	}
	if j.Session != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("session changed to %q", j.Session)
	}
	if err := f.rt.Handoff(context.Background(), &job.Job{ID: "job-y"}); err != ErrNoSession {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
}

func indexOf(l []string, s string) int {
	for i, x := range l {
		if x == s {
			return i
		}
	}
	return -1
}

func lastIndexOf(l []string, s string) int {
	for i := len(l) - 1; i >= 0; i-- {
		if l[i] == s {
			return i
		}
	}
	return -1
}
