//go:build linux

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestExecHelperProcess is not a test: it is the body of the child process the
// tests below start (the standard os/exec helper-process pattern), so no binary
// has to be built.
func TestExecHelperProcess(t *testing.T) {
	if os.Getenv("SWAPOS_TEST_EXEC_HELPER") != "1" {
		t.Skip("helper process only")
	}
	// os.Args: <test binary> -test.run=... -- __exec-args...
	i := 0
	for i < len(os.Args) && os.Args[i] != "--" {
		i++
	}
	os.Exit(runExec(os.Args[i+1:]))
}

func runHelper(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestExecHelperProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "SWAPOS_TEST_EXEC_HELPER=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestExecSetsNoNewPrivs(t *testing.T) {
	out, err := runHelper(t, "--", "cat", "/proc/self/status")
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	var got string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "NoNewPrivs:") {
			got = strings.TrimSpace(strings.TrimPrefix(l, "NoNewPrivs:"))
		}
	}
	if got != "1" {
		t.Fatalf("NoNewPrivs = %q, want 1\n%s", got, out)
	}
}

func TestExecPassesArgsThrough(t *testing.T) {
	out, err := runHelper(t, "--", "sh", "-c", `printf '%s|%s' "$0" "$1"`, "arg0", "arg 1")
	if err != nil || out != "arg0|arg 1" {
		t.Fatalf("out=%q err=%v, want %q", out, err, "arg0|arg 1")
	}
}

func TestExecUsageAndMissingCommand(t *testing.T) {
	if out, err := runHelper(t); err == nil {
		t.Fatalf("no arguments must fail, got %q", out)
	}
	if out, err := runHelper(t, "--"); err == nil {
		t.Fatalf("no command must fail, got %q", out)
	}
	out, err := runHelper(t, "--", "/nonexistent/agent-binary")
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 127 {
		t.Fatalf("missing command: err=%v out=%q, want exit 127", err, out)
	}
}

func TestExecIsRegistered(t *testing.T) {
	if _, ok := commands["__exec"]; !ok {
		t.Fatal("__exec is not registered")
	}
}
