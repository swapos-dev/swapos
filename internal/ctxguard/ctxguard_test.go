package ctxguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/hook"
)

const sid = "0b7e4a52-1111-4222-8333-444455556666"

func transcript(t *testing.T, tokens int64) string {
	t.Helper()
	line := fmt.Sprintf(`{"type":"assistant","timestamp":"2026-11-24T10:00:01Z","message":{"role":"assistant","model":"test-model","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}`, tokens) + "\n"
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func setup(t *testing.T) string {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv("SWAPOS_STATE_DIR", state)
	t.Setenv("SWAPOS_CONTEXT_SOFT", "")
	t.Setenv("SWAPOS_CONTEXT_HARD", "")
	return state
}

func input(path, session string) *hook.Input {
	return &hook.Input{SessionID: session, TranscriptPath: path, HookEventName: "PostToolUse", ToolName: "Bash"}
}

func note(t *testing.T, in *hook.Input) string {
	t.Helper()
	o, err := Handle(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if o == nil {
		return ""
	}
	return o.AdditionalContext
}

func TestBelowSoftIsSilent(t *testing.T) {
	state := setup(t)
	if n := note(t, input(transcript(t, 139_000), sid)); n != "" {
		t.Fatalf("note = %q", n)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("state dir created below the threshold")
	}
}

func TestSoftOnceThenHardOnce(t *testing.T) {
	state := setup(t)
	hp := filepath.Join(state, "handoff", sid+".md")

	soft := note(t, input(transcript(t, 150_000), sid))
	for _, want := range []string{"75% full (150000 of 200000 tokens)", hp, "Goal, Done, In progress, Next steps, Open questions, Files touched", "under 60 lines", "at 90%"} {
		if !strings.Contains(soft, want) {
			t.Errorf("soft note lacks %q:\n%s", want, soft)
		}
	}
	if n := note(t, input(transcript(t, 152_000), sid)); n != "" {
		t.Fatalf("second soft call must be silent, got %q", n)
	}

	hard := note(t, input(transcript(t, 185_000), sid))
	if !strings.Contains(hard, "92% full") || !strings.Contains(hard, " now") || !strings.Contains(hard, hp) || hard == soft {
		t.Errorf("hard note wrong:\n%s", hard)
	}
	if n := note(t, input(transcript(t, 186_000), sid)); n != "" {
		t.Fatalf("second hard call must be silent, got %q", n)
	}
}

func TestJumpStraightToHardWarnsOnce(t *testing.T) {
	setup(t)
	if n := note(t, input(transcript(t, 190_000), sid)); !strings.Contains(n, "95% full") {
		t.Fatalf("note = %q", n)
	}
	if n := note(t, input(transcript(t, 150_000), sid)); n != "" {
		t.Fatalf("soft must not repeat after a hard warning, got %q", n)
	}
}

func TestSessionsAreIndependent(t *testing.T) {
	setup(t)
	tr := transcript(t, 150_000)
	other := "0b7e4a52-aaaa-4222-8333-444455556666"
	if note(t, input(tr, sid)) == "" || note(t, input(tr, other)) == "" {
		t.Fatal("each session gets its own warning")
	}
}

func TestEnvThresholds(t *testing.T) {
	setup(t)
	t.Setenv("SWAPOS_CONTEXT_SOFT", "0.5")
	t.Setenv("SWAPOS_CONTEXT_HARD", "0.6")
	if n := note(t, input(transcript(t, 110_000), sid)); !strings.Contains(n, "at 60%") || !strings.Contains(n, "55%") {
		t.Fatalf("note = %q", n)
	}
	t.Setenv("SWAPOS_CONTEXT_SOFT", "nonsense")
	if s, _ := Thresholds(); s != DefaultSoft {
		t.Fatalf("invalid env must fall back, got %v", s)
	}
}

func TestBadSessionIDCreatesNothing(t *testing.T) {
	state := setup(t)
	tr := transcript(t, 190_000)
	for _, bad := range []string{"", "../../etc/x", "a/b", "a b", "a.b", strings.Repeat("a", 129), "ü"} {
		if n := note(t, input(tr, bad)); n != "" {
			t.Errorf("session %q produced a note", bad)
		}
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("bad session id created files")
	}
	if _, err := HandoffPath(state, "../x"); err == nil {
		t.Fatal("HandoffPath accepted a bad id")
	}
}

func TestNoTranscriptOrSubagentOrMissingFile(t *testing.T) {
	state := setup(t)
	if note(t, input("", sid)) != "" {
		t.Error("empty transcript path must be silent")
	}
	if note(t, input(filepath.Join(t.TempDir(), "none.jsonl"), sid)) != "" {
		t.Error("missing transcript must be silent")
	}
	in := input(transcript(t, 190_000), sid)
	in.AgentID = "agent-1"
	if note(t, in) != "" {
		t.Error("sub-agent hook must be silent")
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("state created")
	}
}

func TestFileModes(t *testing.T) {
	state := setup(t)
	note(t, input(transcript(t, 150_000), sid))
	for path, want := range map[string]os.FileMode{
		state:                            0o700,
		filepath.Join(state, "handoff"):  0o700,
		filepath.Join(state, "ctxguard"): 0o700,
		filepath.Join(state, "ctxguard", sid+".json"): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, fi.Mode().Perm(), want)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(state, "ctxguard"))
	if len(ents) != 1 {
		t.Errorf("leftover temp files: %v", ents)
	}
}

func TestStateDirResolution(t *testing.T) {
	t.Setenv("SWAPOS_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/xdg")
	if d, _ := StateDir(); d != "/xdg/swapos" {
		t.Fatalf("xdg dir = %q", d)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/u")
	if d, _ := StateDir(); d != "/home/u/.local/state/swapos" {
		t.Fatalf("home dir = %q", d)
	}
}

func TestCorruptStateIsTreatedAsNotWarned(t *testing.T) {
	state := setup(t)
	if err := os.MkdirAll(filepath.Join(state, "ctxguard"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "ctxguard", sid+".json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if note(t, input(transcript(t, 150_000), sid)) == "" {
		t.Fatal("want a warning")
	}
}

func TestEndToEndThroughHookRun(t *testing.T) {
	state := setup(t)
	now = func() time.Time { return time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = time.Now })
	Register()

	run := func(tokens int64) map[string]any {
		raw, _ := json.Marshal(input(transcript(t, tokens), sid))
		var out bytes.Buffer
		if err := hook.Run(context.Background(), "posttooluse", bytes.NewReader(raw), &out); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("output %q: %v", out.String(), err)
		}
		return m
	}
	if m := run(100_000); len(m) != 0 {
		t.Fatalf("below soft: %v", m)
	}
	m := run(150_000)
	hso, _ := m["hookSpecificOutput"].(map[string]any)
	ctxt, _ := hso["additionalContext"].(string)
	if hso["hookEventName"] != "PostToolUse" || !strings.Contains(ctxt, "SwapOS context guard") ||
		!strings.Contains(ctxt, filepath.Join(state, "handoff", sid+".md")) {
		t.Fatalf("output = %v", m)
	}
	if m := run(151_000); len(m) != 0 {
		t.Fatalf("second call must be {}: %v", m)
	}
	b, err := os.ReadFile(filepath.Join(state, "ctxguard", sid+".json"))
	if err != nil || !strings.Contains(string(b), `"soft_at":"2026-11-24T12:00:00Z"`) {
		t.Fatalf("state = %s, %v", b, err)
	}
}
