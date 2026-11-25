package claude

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

func (p *popFactory) group(name string) *popCgroup {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.groups[name]
}

// Finding 1: an account switch must not release the old account's run copy while
// a tool the previous run left behind still lives in the cgroup.
func TestAccountSwitchNeverReleasesUnderLiveOrphans(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	lr.pf.populate("job1", true) // an orphan outlives the agent
	p.finish()
	time.Sleep(30 * time.Millisecond)
	lr.pf.group("job1").failWait.Store(true) // and the kill does not empty the cgroup

	f.rt.cfg.Accounts = StaticAccount{Name: "acct-b", Dir: f.cfgDir}
	err := f.rt.Start(context.Background(), j)
	if err == nil || errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("err = %v, want a retryable refusal", err)
	}
	if a, rel := lr.state(); a != 1 || rel[0] != 0 {
		t.Fatalf("acquired %d releases %v: the old copy was released under a live process", a, rel)
	}
	if len(f.starter.specs) != 1 {
		t.Fatal("nothing may start on the new account meanwhile")
	}

	// Once the cgroup can be emptied the old lease is released and the new one taken.
	lr.pf.group("job1").failWait.Store(false)
	lr.pf.populate("job1", false)
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if a, rel := lr.state(); a != 2 || rel[0] != 1 || rel[1] != 0 {
		t.Fatalf("after the kill: acquired %d releases %v (%v)", a, rel, lr.accounts)
	}
}

// Finding 2: a lease must not stay pinned when Stop failed and the job moved on;
// the reaper releases it as soon as the tree is gone, with no Alive call.
func TestReaperReleasesAfterAFailedStop(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	lr.pf.populate("job1", true)
	lr.pf.group("job1").failWait.Store(true)
	p.exitOnTE = true
	if err := f.rt.Stop(context.Background(), j); err == nil {
		t.Fatal("Stop must report that the cgroup did not empty")
	}
	f.rt.Reap()
	if _, rel := lr.state(); rel[0] != 0 {
		t.Fatalf("reaped while processes remain: %v", rel)
	}
	lr.pf.populate("job1", false) // the orphans finally die
	f.rt.Reap()
	lr.waitReleased(t, 1)
	f.rt.Reap() // idempotent
	if _, rel := lr.state(); !allOnce(rel) {
		t.Fatalf("double release: %v", rel)
	}
}

func TestReaperLeavesRunningJobsAlone(t *testing.T) {
	f, lr := leaseFixture(t)
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	f.rt.Reap()
	f.rt.Reap()
	if _, rel := lr.state(); rel[0] != 0 {
		t.Fatalf("a running job lost its run copy: %v", rel)
	}
}

// exitedStarter returns a process that has already exited when Start returns.
type exitedStarter struct{ fakeStarter }

func (s *exitedStarter) Start(sp ProcSpec) (Process, error) {
	p, err := s.fakeStarter.Start(sp)
	if err == nil {
		s.procs[len(s.procs)-1].finish()
	}
	return p, err
}

// Finding 6: the agent exits before launchWith returns; the exit goroutine's
// release is skipped (launch in progress), so launchWith must do it.
func TestLeaseReleasedWhenAgentExitsDuringLaunch(t *testing.T) {
	f, lr := leaseFixture(t)
	st := &exitedStarter{fakeStarter{rec: f.rec}}
	f.rt.cfg.Starter = st
	for i := range 20 { // the exit goroutine may run before or after the launch settles
		j := &job.Job{ID: "jobx"}
		if err := f.rt.Start(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		lr.waitReleased(t, i+1)
		// A fresh run for the next round.
		f.rt.mu.Lock()
		delete(f.rt.jobs, "jobx")
		f.rt.mu.Unlock()
	}
}

// Finding 7: the daemon's own values cannot be replaced by a job spec.
func TestSpecCannotOverrideDaemonOnlyEnv(t *testing.T) {
	f := newFixture(t)
	f.rt.cfg.BaseEnv = []string{"PATH=/bin", "SWAPOS_SOCKET=/run/daemon.sock", "SWAPOS_STATE_DIR=/var/lib/swapos",
		"SWAPOS_CONTEXT_SOFT=0.6", "SWAPOS_CONTEXT_HARD=0.8"}
	f.spec.ExtraEnv = []string{"SWAPOS_SOCKET=/evil.sock", "SWAPOS_STATE_DIR=/evil", "SWAPOS_CONTEXT_SOFT=1", "SWAPOS_CONTEXT_HARD=1",
		"SWAPOS_POLICY_PATH=/operator/policy", "FOO=bar"}
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	sp, _ := f.starter.last()
	got := lastEnv(sp.Env)
	for k, want := range map[string]string{
		"SWAPOS_SOCKET": "/run/daemon.sock", "SWAPOS_STATE_DIR": "/var/lib/swapos",
		"SWAPOS_CONTEXT_SOFT": "0.6", "SWAPOS_CONTEXT_HARD": "0.8",
		// Other tunables still pass through the spec: that is how an operator sets them.
		"SWAPOS_POLICY_PATH": "/operator/policy", "FOO": "bar",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	n := 0
	for _, kv := range sp.Env {
		if len(kv) > 13 && kv[:13] == "SWAPOS_SOCKET" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d SWAPOS_SOCKET entries", n)
	}
}

func TestJobUserWithoutJobDirsIsRefusedByTheRuntime(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.JobDirs = nil
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("err = %v, want a permanent refusal", err)
	}
	if len(f.starter.specs) != 0 {
		t.Fatal("a job user must never start with the daemon's HOME")
	}
}
