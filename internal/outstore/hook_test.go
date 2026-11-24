package outstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/hook"
)

func input(t *testing.T, tool string, response any) string {
	t.Helper()
	rb, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{
		"session_id": "sess1", "hook_event_name": "PostToolUse", "tool_name": tool,
		"tool_input": map[string]any{"command": "go test ./..."}, "tool_use_id": "toolu_1",
		"tool_response": json.RawMessage(rb),
	}
	b, _ := json.Marshal(in)
	return string(b)
}

// run drives the real hook entrypoint with only the outstore handler registered.
func run(t *testing.T, stdin string) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	if err := hook.Run(context.Background(), hook.EventPostToolUse, strings.NewReader(stdin), &buf); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("hook output is not JSON: %v: %s", err, buf.String())
	}
	return out
}

func bigLog() string {
	var b strings.Builder
	for i := 0; i < 600; i++ {
		b.WriteString("=== RUN   TestSomething\n--- PASS: TestSomething (0.00s)\n")
	}
	b.WriteString("--- FAIL: TestImportant (0.01s)\n    important_test.go:42: expected 3, got 4\nFAIL\n")
	return b.String()
}

func TestMain(m *testing.M) {
	Register()
	os.Exit(m.Run())
}

func TestHandlerNoOps(t *testing.T) {
	t.Setenv("SWAPOS_STATE_DIR", t.TempDir())
	big := strings.Repeat("some output line\n", 2000)
	cases := map[string]string{
		"small output": input(t, "Bash", map[string]any{"stdout": "hello\n", "stderr": "", "interrupted": false, "isImage": false}),
		"image":        input(t, "Bash", map[string]any{"stdout": big, "stderr": "", "interrupted": false, "isImage": true}),
		"string resp":  input(t, "Bash", "Error: exit status 1\n"+big),
		"other tool":   input(t, "Read", map[string]any{"stdout": big}),
	}
	for name, stdin := range cases {
		if out := run(t, stdin); len(out) != 0 {
			t.Errorf("%s: want {}, got %v", name, out)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("SWAPOS_STATE_DIR"), "outputs.db")); err == nil {
		t.Error("no-op cases must not even create the database")
	}
}

func TestHandlerReplacesLargeOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SWAPOS_STATE_DIR", dir)
	orig := bigLog()
	out := run(t, input(t, "Bash", map[string]any{"stdout": orig, "stderr": "warn: x\n", "interrupted": true, "isImage": false}))

	hso, _ := out["hookSpecificOutput"].(map[string]any)
	if hso == nil || hso["hookEventName"] != "PostToolUse" {
		t.Fatalf("unexpected output %v", out)
	}
	upd, ok := hso["updatedToolOutput"].(map[string]any)
	if !ok {
		t.Fatalf("updatedToolOutput missing or wrong type: %v", hso)
	}
	for _, k := range []string{"stdout", "stderr", "interrupted", "isImage"} {
		if _, ok := upd[k]; !ok {
			t.Errorf("missing key %s in %v", k, upd)
		}
	}
	if len(upd) != 4 {
		t.Errorf("shape must keep exactly the 4 keys sent: %v", upd)
	}
	if upd["interrupted"] != true || upd["isImage"] != false {
		t.Errorf("flags must be copied unchanged: %v", upd)
	}
	stdout := upd["stdout"].(string)
	if len(stdout) >= len(orig)*8/10 {
		t.Errorf("not compacted: %d vs %d", len(stdout), len(orig))
	}
	for _, want := range []string{"--- FAIL: TestImportant", "important_test.go:42: expected 3, got 4"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("signal line lost: %q", want)
		}
	}
	m := regexp.MustCompile(`stored as (out_[0-9a-f]{12}) \((\d+) lines, (\d+) bytes\); read with: swapos out show out_[0-9a-f]{12} --lines A:B \| swapos out search out_[0-9a-f]{12} "<words>"\]$`).FindStringSubmatch(stdout)
	if m == nil {
		t.Fatalf("footer missing or malformed:\n%s", stdout[max(0, len(stdout)-300):])
	}
	if m[3] != fmt.Sprint(len(orig)) {
		t.Errorf("footer byte count %s != %d", m[3], len(orig))
	}
	if !strings.Contains(upd["stderr"].(string), "swapos: full stderr stored as out_") {
		t.Errorf("stderr footer missing: %q", upd["stderr"])
	}

	// The original is retrievable and indexed.
	st, err := Open(filepath.Join(dir, "outputs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r, err := st.Get(context.Background(), m[1])
	if err != nil || r.Body != orig || r.Stream != "stdout" || r.ToolUseID != "toolu_1" || r.SessionID != "sess1" || r.Command != "go test ./..." {
		t.Fatalf("stored record wrong: %v %+v", err, r.Stream)
	}
	hits, err := st.Search(context.Background(), m[1], "TestImportant", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search: %v %v", hits, err)
	}
}

func TestHandlerIncompressibleNotReplaced(t *testing.T) {
	t.Setenv("SWAPOS_OUT_THRESHOLD", "1000")
	dir := t.TempDir()
	t.Setenv("SWAPOS_STATE_DIR", dir)
	var b strings.Builder
	words := []string{"alpha", "bravo", "delta", "gamma", "omega", "sigma", "theta", "zeta"}
	for i := 0; i < 150; i++ { // distinct lines, under the 200-line cap
		fmt.Fprintf(&b, "%s/%s-%d: %s %x\n", words[i%8], words[(i*3)%8], i*7919, words[(i*5)%8], i*104729)
	}
	out := run(t, input(t, "Bash", map[string]any{"stdout": b.String(), "stderr": "", "interrupted": false, "isImage": false}))
	hso := out["hookSpecificOutput"].(map[string]any)
	if _, has := hso["updatedToolOutput"]; has {
		t.Fatal("output must not be replaced when compaction gains too little")
	}
	if ctx, _ := hso["additionalContext"].(string); !regexp.MustCompile(`out_[0-9a-f]{12}`).MatchString(ctx) {
		t.Fatalf("handle missing in additionalContext: %v", hso)
	}
}

func TestHandlerStoreFailureLeavesOutputUnchanged(t *testing.T) {
	// SWAPOS_STATE_DIR points below a regular file, so the store cannot be opened.
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_STATE_DIR", filepath.Join(f, "sub"))
	out := run(t, input(t, "Bash", map[string]any{"stdout": bigLog(), "stderr": "", "interrupted": false, "isImage": false}))
	hso := out["hookSpecificOutput"].(map[string]any)
	if _, has := hso["updatedToolOutput"]; has {
		t.Fatal("output replaced although the store failed")
	}
	if note, _ := hso["additionalContext"].(string); !strings.Contains(note, "swapos hook outstore") {
		t.Fatalf("expected an error note, got %v", hso)
	}
}

func TestThresholdEnv(t *testing.T) {
	t.Setenv("SWAPOS_STATE_DIR", t.TempDir())
	t.Setenv("SWAPOS_OUT_THRESHOLD", "100000")
	if out := run(t, input(t, "Bash", map[string]any{"stdout": bigLog(), "stderr": "", "interrupted": false, "isImage": false})); len(out) != 0 {
		t.Fatalf("below raised threshold should be a no-op, got %v", out)
	}
}

func TestHandlerKeepsUnknownResponseFields(t *testing.T) {
	t.Setenv("SWAPOS_STATE_DIR", t.TempDir())
	out := run(t, input(t, "Bash", map[string]any{"stdout": bigLog(), "stderr": "", "interrupted": false, "isImage": false, "noOutputExpected": false}))
	hso, _ := out["hookSpecificOutput"].(map[string]any)
	upd, _ := hso["updatedToolOutput"].(map[string]any)
	if _, ok := upd["noOutputExpected"]; !ok {
		t.Fatalf("unknown field dropped: %v", upd)
	}
	if s, _ := upd["stdout"].(string); !strings.Contains(s, "TestImportant") || !strings.Contains(s, "swapos: full stdout stored as out_") {
		t.Fatalf("stdout not replaced as expected: %q", s)
	}
}
