package cgroup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// TestIntegrationKillTree needs a real delegated cgroup v2 directory and root.
// It is skipped unless SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT are set.
func TestIntegrationKillTree(t *testing.T) {
	if os.Getenv("SWAPOS_CGROUP_TEST") != "1" {
		t.Skip("set SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT to run")
	}
	root := os.Getenv("SWAPOS_CGROUP_ROOT")
	if root == "" {
		t.Skip("SWAPOS_CGROUP_ROOT not set")
	}
	m := &Manager{Root: root}
	g, err := m.Create("itest", Limits{PidsMax: 64})
	if errors.Is(err, ErrNoController) {
		t.Skipf("cannot enable controllers in %s: %v", root, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Remove() }()

	dir, err := g.OpenDir()
	if err != nil {
		t.Fatal(err)
	}
	// The inner sleep is backgrounded, so it escapes the shell's job; both must die.
	cmd := exec.Command("sh", "-c", "sleep 300 & sleep 300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	if err := cmd.Start(); err != nil {
		_ = dir.Close()
		t.Skipf("CgroupFD start unsupported here: %v", err)
	}
	_ = dir.Close()
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()

	var pids []int
	for i := 0; i < 100 && len(pids) < 3; i++ {
		time.Sleep(20 * time.Millisecond)
		pids, _ = g.Procs()
	}
	if len(pids) < 3 {
		t.Fatalf("expected sh and two sleeps in the group, got %v", pids)
	}
	if err := g.Kill(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.WaitEmpty(ctx); err != nil {
		t.Fatal(err)
	}
	<-waited
	for _, p := range pids {
		deadline := time.Now().Add(3 * time.Second)
		for syscall.Kill(p, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond) // a zombie awaiting its reaper is fine to wait out
		}
		if err := syscall.Kill(p, 0); err == nil {
			t.Errorf("pid %d still exists after Kill", p)
		}
	}
}
