package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/audit/emit"
)

func TestAuditEndToEnd(t *testing.T) {
	r := start(t, false, 0)
	ctx := context.Background()

	dir := filepath.Join(r.cfg.StateDir, "audit")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("audit dir: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, audit.DaemonFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("audit file: %v %v", fi, err)
	}

	// What the policy hook does inside an agent: socket and state dir from the
	// environment. The state dir is a different one, so a fallback write would
	// show up there.
	hookState := t.TempDir()
	t.Setenv("SWAPOS_SOCKET", r.cfg.Socket)
	t.Setenv("SWAPOS_STATE_DIR", hookState)
	emit.Emit(ctx, audit.Record{Time: time.Now(), SessionID: "sess", ToolUseID: "tu1", Tool: "Bash", Cwd: "/w",
		Decision: "deny", Rules: []audit.Rule{{ID: "no-force-push", Decision: "deny", Source: "p.yaml"}},
		Reason: "swapos policy deny: no-force-push", InputSHA256: audit.Digest([]byte(`{"command":"git push -f"}`)),
		Summary: "git push -f"})

	res, err := r.client.AuditList(ctx, api.AuditQuery{Session: "sess"})
	if err != nil || len(res.Records) != 1 || res.Skipped != 0 {
		t.Fatalf("list = %+v, %v", res, err)
	}
	if g := res.Records[0]; g.ToolUseID != "tu1" || g.Decision != "deny" || g.Rules[0].ID != "no-force-push" || g.Summary != "git push -f" {
		t.Errorf("record = %+v", g)
	}
	if _, err := os.Stat(filepath.Join(hookState, "audit")); err == nil {
		t.Error("hook wrote a fallback file although the daemon was up")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, audit.DaemonFile))
	if strings.Count(string(raw), "\n") != 1 {
		t.Errorf("policy.jsonl:\n%s", raw)
	}

	// A fallback file left by a hook while the daemon was down is merged in.
	fb, err := audit.NewWriter(filepath.Join(dir, audit.FallbackFile))
	if err != nil {
		t.Fatal(err)
	}
	fb.Write(audit.Record{Time: time.Now().Add(time.Second), SessionID: "sess", Tool: "Write", Decision: "ask"})
	fb.Close()
	if res, _ := r.client.AuditList(ctx, api.AuditQuery{Session: "sess"}); len(res.Records) != 2 || res.Records[1].Tool != "Write" {
		t.Errorf("merged list = %+v", res)
	}
}
