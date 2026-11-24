package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
)

func seedAudit(t *testing.T, state string) {
	t.Helper()
	dir := filepath.Join(state, "audit")
	w, err := audit.NewWriter(filepath.Join(dir, audit.DaemonFile))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fb, err := audit.NewWriter(filepath.Join(dir, audit.FallbackFile))
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	now := time.Now()
	long := strings.Repeat("x", 200)
	for _, e := range []struct {
		w *audit.Writer
		r audit.Record
	}{
		{w, audit.Record{Time: now.Add(-3 * time.Hour), SessionID: "old", Tool: "Bash", Decision: "allow", Summary: "ls"}},
		{w, audit.Record{Time: now.Add(-2 * time.Minute), SessionID: "s1", Tool: "Bash", Decision: "deny",
			Rules: []audit.Rule{{ID: "no-force-push", Decision: "deny"}}, Summary: "git push -f\x1b[31m"}},
		{fb, audit.Record{Time: now.Add(-1 * time.Minute), SessionID: "s1", Tool: "Write", Decision: "ask",
			Rules: []audit.Rule{{ID: "ask-env", Decision: "ask"}, {ID: "b", Decision: "ask"}}, Summary: long}},
	} {
		if err := e.w.Write(e.r); err != nil {
			t.Fatal(err)
		}
	}
	// a damaged line must be skipped and reported
	f, _ := os.OpenFile(filepath.Join(dir, audit.FallbackFile), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("garbage\n")
	f.Close()
}

func TestAuditCLIReadsFilesWithoutDaemon(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SWAPOS_STATE_DIR", state)
	seedAudit(t, state)
	sock := filepath.Join(t.TempDir(), "none.sock")

	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := runAudit(append(args, "--socket", sock), &o, &e)
		return code, o.String(), e.String()
	}
	code, out, errOut := run()
	if code != 0 || !strings.Contains(errOut, "daemon not reachable") || !strings.Contains(errOut, "1 unreadable") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "TIME") {
		t.Fatalf("table:\n%s", out)
	}
	if !strings.Contains(lines[2], "no-force-push") || !strings.Contains(lines[2], "git push -f") || strings.Contains(lines[2], "\x1b") {
		t.Errorf("deny row: %q", lines[2])
	}
	if !strings.Contains(lines[3], "ask-env,b") || !strings.Contains(lines[3], "…") || strings.Contains(lines[3], strings.Repeat("x", 81)) {
		t.Errorf("summary not truncated to 80: %q", lines[3])
	}

	if _, out, _ := run("--session", "s1"); strings.Contains(out, "old") || strings.Count(out, "\n") != 3 {
		t.Errorf("--session:\n%s", out)
	}
	if _, out, _ := run("--decision", "deny"); strings.Count(out, "\n") != 2 {
		t.Errorf("--decision:\n%s", out)
	}
	if _, out, _ := run("--since", "1h"); strings.Count(out, "\n") != 3 {
		t.Errorf("--since:\n%s", out)
	}
	if _, out, _ := run("--limit", "1"); !strings.Contains(out, "ask-env") || strings.Count(out, "\n") != 2 {
		t.Errorf("--limit keeps the newest:\n%s", out)
	}
	_, out, _ = run("--json", "--limit", "2")
	var res api.AuditResponse
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Records) != 2 || res.Skipped != 1 {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	for _, bad := range [][]string{{"--decision", "x"}, {"--limit", "0"}, {"--since", "-1h"}, {"extra"}} {
		if code, _, _ := run(bad...); code != 2 {
			t.Errorf("%v: exit %d, want 2", bad, code)
		}
	}
}

func TestAuditCLIUsesDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "swaud")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	state := t.TempDir() // empty: proves the rows came from the daemon, not the files
	t.Setenv("SWAPOS_STATE_DIR", state)
	log, err := audit.Open(filepath.Join(dir, "audit"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	log.Append(audit.Record{Time: time.Now(), SessionID: "d", Tool: "Bash", Decision: "deny", Summary: "from daemon"})

	sock := filepath.Join(dir, "d.sock")
	l, err := api.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- api.Serve(ctx, l, api.NewHandler(nil, nil, "t", api.WithAudit(log))) }()
	defer func() { stop(); <-done }()

	var o, e bytes.Buffer
	if code := runAudit([]string{"--socket", sock}, &o, &e); code != 0 || !strings.Contains(o.String(), "from daemon") || e.Len() != 0 {
		t.Fatalf("exit %d\nstdout %q\nstderr %q", code, o.String(), e.String())
	}
}
