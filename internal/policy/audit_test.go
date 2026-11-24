package policy_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/hook"
	"github.com/swapos-dev/swapos/internal/policy"
)

// auditEnv points the policy path and the state dir at temp dirs and returns the
// audit dir. No daemon socket is set, so records go to the fallback file.
func auditEnv(t *testing.T, policyYAML string) string {
	t.Helper()
	pdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pdir, "p.yaml"), []byte(policyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv("SWAPOS_POLICY_PATH", pdir)
	t.Setenv("SWAPOS_STATE_DIR", state)
	t.Setenv("SWAPOS_SOCKET", "")
	return filepath.Join(state, "audit")
}

func input(tool string, ti map[string]any) *hook.Input {
	raw, _ := json.Marshal(ti)
	return &hook.Input{SessionID: "s1", ToolUseID: "t1", AgentID: "a1", Cwd: "/work/app",
		HookEventName: "PreToolUse", ToolName: tool, ToolInput: raw}
}

func TestHandlerAuditsDecisions(t *testing.T) {
	dir := auditEnv(t, e2ePolicy)
	ctx := context.Background()

	out, err := policy.Handler(ctx, input("Bash", map[string]any{"command": "git push -f origin x"}))
	if err != nil || out == nil || out.Decision != "deny" {
		t.Fatalf("deny = %+v, %v", out, err)
	}
	out, err = policy.Handler(ctx, input("Write", map[string]any{"file_path": "/work/app/.env", "content": "SECRET=1"}))
	if err != nil || out == nil || out.Decision != "ask" {
		t.Fatalf("ask = %+v, %v", out, err)
	}
	// no rule matches: no decision, no record
	if out, err = policy.Handler(ctx, input("Bash", map[string]any{"command": "git status"})); err != nil || out != nil {
		t.Fatalf("none = %+v, %v", out, err)
	}

	res, err := audit.Read(dir, audit.Filter{})
	if err != nil || res.Skipped != 0 || len(res.Records) != 2 {
		t.Fatalf("records = %+v, %v", res, err)
	}
	d, a := res.Records[0], res.Records[1]
	if d.Decision != "deny" || d.Tool != "Bash" || d.Summary != "git push -f origin x" || d.SessionID != "s1" ||
		d.AgentID != "a1" || d.ToolUseID != "t1" || d.Cwd != "/work/app" ||
		len(d.Rules) != 1 || d.Rules[0].ID != "no-force-push" || !strings.Contains(d.Reason, "no-force-push") {
		t.Errorf("deny record = %+v", d)
	}
	if want := audit.Digest(input("Bash", map[string]any{"command": "git push -f origin x"}).ToolInput); d.InputSHA256 != want {
		t.Errorf("digest = %s", d.InputSHA256)
	}
	if a.Decision != "ask" || a.Summary != "/work/app/.env" {
		t.Errorf("ask record = %+v", a)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, audit.FallbackFile))
	if strings.Contains(string(raw), "SECRET=1") {
		t.Error("the audit log holds tool_input content")
	}
}

func TestHandlerAuditsErrors(t *testing.T) {
	dir := auditEnv(t, "version: 1\nrules:\n  - id: x\n    bogus: 1\n")
	out, err := policy.Handler(context.Background(), input("Bash", map[string]any{"command": "ls"}))
	if err == nil || out != nil {
		t.Fatalf("want the error as before, got %+v, %v", out, err)
	}
	res, _ := audit.Read(dir, audit.Filter{})
	if len(res.Records) != 1 || res.Records[0].Decision != "error" || res.Records[0].Reason != err.Error() {
		t.Fatalf("records = %+v", res.Records)
	}
}

func TestHandlerDecisionSurvivesAuditFailure(t *testing.T) {
	auditEnv(t, e2ePolicy)
	// A dead socket and a state dir that cannot be written: the fallback path is a
	// regular file where the audit directory should be.
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "audit"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_STATE_DIR", state)
	t.Setenv("SWAPOS_SOCKET", filepath.Join(t.TempDir(), "dead.sock"))

	out, err := policy.Handler(context.Background(), input("Bash", map[string]any{"command": "git push --force"}))
	if err != nil || out == nil || out.Decision != "deny" || !strings.Contains(out.Reason, "no-force-push") {
		t.Fatalf("decision changed by an audit failure: %+v, %v", out, err)
	}
}
