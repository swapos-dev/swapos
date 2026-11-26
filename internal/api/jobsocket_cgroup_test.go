//go:build linux

package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
)

const helperEnv = "SWAPOS_JOBSOCKET_HELPER"

// TestJobSocketHelperProcess is the process the integration test starts inside a
// job cgroup: it asks the job socket for its own job and for the job list, and
// prints the two status codes.
func TestJobSocketHelperProcess(t *testing.T) {
	spec := os.Getenv(helperEnv) // "<socket> <job id>"
	if spec == "" {
		t.Skip("helper process of TestIntegrationCallerFromRealCgroup")
	}
	sock, id, _ := strings.Cut(spec, " ")
	code := func(err error) int {
		var se *StatusError
		switch {
		case err == nil:
			return 200
		case errors.As(err, &se):
			return se.Status
		}
		return -1
	}
	c := NewClient(sock)
	defer c.Close()
	ctx := context.Background()
	_, e1 := c.Get(ctx, id)
	_, e2 := c.List(ctx)
	fmt.Printf("RESULT own=%d list=%d\n", code(e1), code(e2))
}

// TestIntegrationCallerFromRealCgroup connects to the job socket from a process
// that really runs in a job cgroup (started with CLONE_INTO_CGROUP) and from this
// process, which does not. It needs root, cgroup v2 and SWAPOS_CGROUP_TEST=1;
// SWAPOS_CGROUP_ROOT is the delegated directory below /sys/fs/cgroup (default
// /sys/fs/cgroup/swapos).
func TestIntegrationCallerFromRealCgroup(t *testing.T) {
	if os.Getenv("SWAPOS_CGROUP_TEST") != "1" {
		t.Skip("set SWAPOS_CGROUP_TEST=1 (as root, with cgroup v2) to run")
	}
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		t.Skip("no cgroup v2 at /sys/fs/cgroup")
	}
	root := os.Getenv("SWAPOS_CGROUP_ROOT")
	if root == "" {
		root = "/sys/fs/cgroup/swapos"
	}
	rel, ok := strings.CutPrefix(root, "/sys/fs/cgroup")
	if !ok {
		t.Skipf("SWAPOS_CGROUP_ROOT %s is not below /sys/fs/cgroup", root)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Skipf("cannot create %s: %v", root, err)
	}
	name := fmt.Sprintf("itest-%d", os.Getpid())
	g, err := (&cgroup.Manager{Root: root}).Create(name, cgroup.Limits{PidsMax: 64})
	if errors.Is(err, cgroup.ErrNoController) {
		t.Skipf("cannot enable controllers in %s: %v", root, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Kill(); _ = g.Remove() }()

	f := newFake()
	f.add(name, "", job.Running)
	f.specs[name] = job.RunSpec{Dir: "/", Prompt: "p"}

	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	sock := filepath.Join(short, "job.sock")
	l, err := ListenWith(sock, ListenOptions{SocketMode: 0o660, Allow: JobRule(nil)})
	if err != nil {
		t.Fatal(err)
	}
	ident := &Identifier{CgroupRoot: rel}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeWith(ctx, l, jobHandler(f, JobSocketConfig{}), ident.ConnContext) }()
	defer func() { cancel(); <-done }()

	// A process outside every job cgroup: health only.
	c := NewClient(sock)
	defer c.Close()
	if _, err := c.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
	var se *StatusError
	if _, err := c.Get(ctx, name); !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("a caller outside a job cgroup must get 403 for a job route, got %v", err)
	}

	// A process inside the job cgroup: its own job, nothing admin.
	dir, err := g.OpenDir()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestJobSocketHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"="+sock+" "+name)
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Skipf("CgroupFD start unsupported here: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("helper: %v\n%s", err, out.String())
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("helper timed out\n%s", out.String())
	}
	if !strings.Contains(out.String(), "RESULT own=200 list=403") {
		t.Fatalf("helper in the job cgroup: want own=200 list=403, got:\n%s", out.String())
	}
}
