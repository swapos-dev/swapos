package claude

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
)

// TestIntegrationAdoptAfterRestart needs a real delegated cgroup v2 directory and
// root. It is skipped unless SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT are set.
// A shell script stands in for claude: it runs `sleep` and carries the session id
// in its arguments. The first runtime starts it and is dropped, a second runtime
// adopts it, and Stop kills it.
func TestIntegrationAdoptAfterRestart(t *testing.T) {
	if os.Getenv("SWAPOS_CGROUP_TEST") != "1" {
		t.Skip("set SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT to run")
	}
	root := os.Getenv("SWAPOS_CGROUP_ROOT")
	if root == "" || os.Geteuid() != 0 {
		t.Skip("needs SWAPOS_CGROUP_ROOT and root")
	}
	tmp := t.TempDir()
	agent := filepath.Join(tmp, "agent.sh")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\nsleep 300 &\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	store, logs, cfgDir := filepath.Join(tmp, "store"), filepath.Join(tmp, "logs"), filepath.Join(tmp, "cfg")
	for _, d := range []string{store, logs, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cgs := ManagerCgroups{M: &cgroup.Manager{Root: root}}
	mk := func(lockDir string) *Runtime {
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		return NewRuntime(RuntimeConfig{
			Binary: agent,
			Specs: func(string) (RunSpec, error) {
				return RunSpec{Dir: tmp, Prompt: "x", Limits: cgroup.Limits{PidsMax: 64}}, nil
			},
			Accounts:    StaticAccount{Name: "acct", Dir: cfgDir},
			Cgroups:     cgs,
			Store:       store,
			LockDir:     lockDir,
			Logs:        logs,
			StopGrace:   time.Second,
			KillTimeout: 10 * time.Second,
		})
	}
	j := &job.Job{ID: "itest-adopt"}
	rt1 := mk(filepath.Join(tmp, "locks1"))
	if err := rt1.Start(context.Background(), j); err != nil {
		t.Skipf("cannot start inside a cgroup here: %v", err)
	}
	t.Cleanup(func() { _ = rt1.Stop(context.Background(), j) })
	// rt1 is dropped: a second runtime (the restarted daemon) has no record of it.
	rt2 := mk(filepath.Join(tmp, "locks2"))
	ok, err := rt2.Adopt(context.Background(), j)
	if err != nil || !ok {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	if !rt2.Alive(j) {
		t.Fatal("adopted job must be alive")
	}
	if err := rt2.Stop(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	g, err := cgs.Create(j.ID, cgroup.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Remove() }()
	if p, _ := g.Populated(); p {
		t.Fatal("cgroup still populated after Stop")
	}
}
