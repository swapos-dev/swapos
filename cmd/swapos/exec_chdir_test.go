//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runHelperWithDir(t *testing.T, dir *os.File, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestExecHelperProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "SWAPOS_TEST_EXEC_HELPER=1")
	if dir != nil {
		cmd.ExtraFiles = []*os.File{dir}
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// --chdir-fd 3 changes into the directory handed over as fd 3 and closes it, so
// the agent starts there and does not inherit the descriptor.
func TestExecChdirFd(t *testing.T) {
	d, _ := filepath.EvalSymlinks(t.TempDir())
	f, err := os.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out, err := runHelperWithDir(t, f, "--chdir-fd", "3", "--", "sh", "-c", `pwd -P; if [ -e /proc/self/fd/3 ]; then echo fd3-open; fi`)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := strings.TrimSpace(out); got != d {
		t.Errorf("output %q, want exactly %q (cwd, and fd 3 closed)", got, d)
	}
}

func TestExecChdirFdFailsClosed(t *testing.T) {
	// Not a directory (a regular file): fchdir fails, the agent must not run.
	file, _ := os.Create(filepath.Join(t.TempDir(), "x"))
	defer file.Close()
	for name, tc := range map[string]struct {
		f    *os.File
		args []string
	}{
		"not a directory": {file, []string{"--chdir-fd", "3", "--", "echo", "RAN"}},
		"no descriptor":   {nil, []string{"--chdir-fd", "3", "--", "echo", "RAN"}},
		"bad number":      {nil, []string{"--chdir-fd", "x", "--", "echo", "RAN"}},
		"stdin":           {nil, []string{"--chdir-fd", "0", "--", "echo", "RAN"}},
	} {
		out, err := runHelperWithDir(t, tc.f, tc.args...)
		if err == nil || strings.Contains(out, "RAN") {
			t.Errorf("%s: err=%v out=%q", name, err, out)
		}
	}
}
