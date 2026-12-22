//go:build unix

package claude

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func taskLine(text string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":"2026-11-24T10:00:00Z","message":{"role":"user","content":%q}}`+"\n", text)
}

func TestHandoffReadsTheTailNotTheHead(t *testing.T) {
	var b bytes.Buffer
	b.WriteString(taskLine("HEAD TASK"))
	pad := fmt.Sprintf(`{"type":"summary","pad":%q}`+"\n", strings.Repeat("x", 1000))
	for int64(b.Len()) < DefaultMaxWindow+(2<<20) {
		b.WriteString(pad)
	}
	b.WriteString(taskLine("TAIL TASK"))
	out, err := buildHandoffFrom(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "HEAD TASK") || !strings.Contains(out, "TAIL TASK") {
		t.Fatalf("handoff must come from the last window:\n%.300s", out)
	}
}

func TestHandoffSkipsHugeLinesAndCapsFiles(t *testing.T) {
	var b bytes.Buffer
	b.WriteString(taskLine("the task"))
	b.WriteString(`{"type":"user","message":{"role":"user","content":"` + strings.Repeat("z", 2<<20) + `"}}` + "\n") // > 1 MiB
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&b, `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t%d","name":"Write","input":{"file_path":"/f/%d-%s"}}]}}`+"\n", i, i, strings.Repeat("p", 2000))
	}
	out, err := buildHandoffFrom(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "the task") {
		t.Error("task lost")
	}
	n := strings.Count(out, "\n- /f/")
	if n != maxHandoffFiles {
		t.Errorf("files listed = %d, want %d", n, maxHandoffFiles)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "- /f/") && len(l) > maxHandoffPathBytes+len("- …")+4 {
			t.Fatalf("path not clipped: %d bytes", len(l))
		}
	}
	// ContextUsage also skips the huge line
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ContextUsage(p, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRootRefusesSymlinkedParents(t *testing.T) {
	e := newEnv(t)
	// another job's slug dir inside the same store
	other := filepath.Join(e.dir, "victim")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "sess.jsonl"), fixture(t, "limit_resets.jsonl"), 0o644); err != nil {
		t.Fatal(err)
	}
	// replace our slug dir by a symlink to it
	if err := os.RemoveAll(filepath.Join(e.dir, "slug")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(e.dir, "slug")); err != nil {
		t.Fatal(err)
	}
	// os.Root allows a symlink that stays inside the store, so the nested open
	// is what must refuse: the file is reached through the link only if allowed.
	o, err := e.p.Observe(context.Background(), e.job)
	if err == nil && o.LimitHit {
		t.Fatal("a symlinked slug dir let the probe read another job's transcript")
	}
	// a symlink out of the store is refused too
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "sess.jsonl"), fixture(t, "limit_resets.jsonl"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.dir, "slug")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.dir, "slug")); err != nil {
		t.Fatal(err)
	}
	if o, err := e.p.Observe(context.Background(), e.job); err == nil && o.LimitHit {
		t.Fatal("a symlink out of the store was followed")
	}
}

func TestSubagentCapsAndSymlinkedDir(t *testing.T) {
	e := newEnv(t)
	e.add("user1.jsonl")
	sub := filepath.Dir(e.subPath("x"))
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxSubagentFiles+50; i++ {
		if err := os.WriteFile(e.subPath(fmt.Sprintf("a%04d", i)), fixture(t, "user1.jsonl"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.observe()
	if n := followedCount(e.p.jobs["job-1"]); n > maxSubagentFiles+1 {
		t.Fatalf("tracked files = %d, cap %d", n, maxSubagentFiles+1)
	}
	// subagents replaced by a symlink: nothing is listed
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), sub); err != nil {
		t.Fatal(err)
	}
	if names := e.p.subagentNames(e.p.jobs["job-1"]); len(names) != 0 {
		t.Fatalf("symlinked dir listed: %v", names)
	}
}
