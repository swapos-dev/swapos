package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// capture runs f with stdout and stderr redirected and returns what was written.
func capture(t *testing.T, f func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	rc := f()
	os.Stdout, os.Stderr = oldOut, oldErr
	w.Close()
	b, _ := io.ReadAll(r)
	return rc, string(b)
}

func TestPolicyCLI(t *testing.T) {
	t.Setenv("SWAPOS_POLICY_PATH", "../../packages/policies")

	rc, out := capture(t, func() int { return runPolicy([]string{"check"}) })
	if rc != 0 || !strings.Contains(out, "no-force-push") || !strings.Contains(out, "no errors") {
		t.Errorf("check rc=%d out=%q", rc, out)
	}

	rc, out = capture(t, func() int {
		return runPolicy([]string{"test", "--tool", "Bash", "--input", `{"command":"sudo git push -f"}`, "--cwd", "/tmp"})
	})
	if rc != 0 || !strings.Contains(out, "decision: ask") || !strings.Contains(out, "matched:  no-force-push") {
		t.Errorf("test rc=%d out=%q", rc, out)
	}

	rc, out = capture(t, func() int {
		return runPolicy([]string{"test", "--tool", "Bash", "--input", `{"command":"ls"}`, "--cwd", "/tmp"})
	})
	if rc != 0 || !strings.Contains(out, "decision: none") {
		t.Errorf("no-match rc=%d out=%q", rc, out)
	}

	if rc, _ := capture(t, func() int { return runPolicy([]string{"test", "--tool", "Bash", "--input", "{bad"}) }); rc != 2 {
		t.Errorf("bad json rc=%d", rc)
	}
	if rc, _ := capture(t, func() int { return runPolicy(nil) }); rc != 2 {
		t.Errorf("usage rc=%d", rc)
	}

	t.Setenv("SWAPOS_POLICY_PATH", t.TempDir()+"/missing:"+writeBad(t))
	rc, out = capture(t, func() int { return runPolicy([]string{"check"}) })
	if rc != 1 || !strings.Contains(out, "bad.yaml") {
		t.Errorf("invalid check rc=%d out=%q", rc, out)
	}
	rc, out = capture(t, func() int { return runPolicy([]string{"test", "--tool", "Bash", "--cwd", "/tmp"}) })
	if rc != 1 || !strings.Contains(out, "decision: ask") {
		t.Errorf("invalid test rc=%d out=%q", rc, out)
	}
}

func writeBad(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(d+"/bad.yaml", []byte("version: 1\nrules: [oops\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}
