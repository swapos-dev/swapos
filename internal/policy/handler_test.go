package policy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/hook"
	"github.com/swapos-dev/swapos/internal/policy"
)

const e2ePolicy = `version: 1
rules:
  - id: no-force-push
    tools: [Bash]
    decision: deny
    reason: "Force-push needs a human"
    match:
      command_regex: ['^git push (.* )?(--force|-f)( |$)']
  - id: ask-env
    tools: [Write, Edit]
    decision: ask
    reason: "env files are edited by a human"
    match:
      path: ['**/.env*']
`

// run pipes a Claude Code PreToolUse payload through hook.Run and decodes stdout.
func run(t *testing.T, payload map[string]any) (map[string]any, string) {
	t.Helper()
	in, _ := json.Marshal(payload)
	var out bytes.Buffer
	if err := hook.Run(context.Background(), "pretooluse", bytes.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}
	return m, out.String()
}

func pre(tool string, input map[string]any) map[string]any {
	return map[string]any{
		"session_id": "s1", "cwd": "/work/app", "hook_event_name": "PreToolUse",
		"tool_name": tool, "tool_input": input, "tool_use_id": "t1",
	}
}

func hso(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	h, ok := m["hookSpecificOutput"].(map[string]any)
	if !ok {
		t.Fatalf("no hookSpecificOutput in %v", m)
	}
	return h
}

func TestEndToEnd(t *testing.T) {
	policy.Register() // hook.Register is global; this test binary has no other registrations
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "p.yaml"), []byte(e2ePolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_POLICY_PATH", dir)
	t.Setenv("SWAPOS_STATE_DIR", t.TempDir()) // decisions are audited; keep that out of the real state dir
	t.Setenv("SWAPOS_SOCKET", "")

	t.Run("deny", func(t *testing.T) {
		m, _ := run(t, pre("Bash", map[string]any{"command": "cd x && /usr/bin/git push -f"}))
		h := hso(t, m)
		if h["hookEventName"] != "PreToolUse" || h["permissionDecision"] != "deny" ||
			!strings.Contains(h["permissionDecisionReason"].(string), "no-force-push") {
			t.Errorf("%v", h)
		}
	})
	t.Run("ask", func(t *testing.T) {
		m, _ := run(t, pre("Write", map[string]any{"file_path": "/work/app/.env", "content": "X=1"}))
		h := hso(t, m)
		if h["permissionDecision"] != "ask" || !strings.Contains(h["permissionDecisionReason"].(string), "ask-env") {
			t.Errorf("%v", h)
		}
	})
	t.Run("no match gives empty object", func(t *testing.T) {
		m, raw := run(t, pre("Bash", map[string]any{"command": "git status"}))
		if len(m) != 0 || strings.TrimSpace(raw) != "{}" {
			t.Errorf("got %q", raw)
		}
	})
	t.Run("invalid tool_input asks", func(t *testing.T) {
		p := pre("Bash", nil)
		p["tool_input"] = []int{1}
		h := hso(t, func() map[string]any { m, _ := run(t, p); return m }())
		if h["permissionDecision"] != "ask" || !strings.Contains(h["permissionDecisionReason"].(string), "tool_input") {
			t.Errorf("%v", h)
		}
	})
	t.Run("invalid policy file asks and names the file", func(t *testing.T) {
		bad := t.TempDir()
		if err := os.WriteFile(filepath.Join(bad, "broken.yaml"), []byte("version: 1\nrules:\n  - id: x\n    bogus: 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SWAPOS_POLICY_PATH", bad)
		m, _ := run(t, pre("Bash", map[string]any{"command": "ls"}))
		h := hso(t, m)
		if h["permissionDecision"] != "ask" || !strings.Contains(h["permissionDecisionReason"].(string), "broken.yaml") {
			t.Errorf("%v", h)
		}
	})
}
