package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Finding 3: a success line left by an earlier run is not this run's end.
func TestAdoptedStaleSuccessLineIsNotStatusZero(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	logDir := filepath.Join(a.logs, "job1")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := `{"type":"result","subtype":"success","is_error":false}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "stdout.jsonl"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	p.finish() // died before writing anything
	waitFor(t, func() bool { exited, _ := a.rt.Exit(a.job); return exited })
	if _, err := a.rt.Exit(a.job); !errors.Is(err, ErrExitUnknown) {
		t.Fatalf("stale result line must not mean status 0, got %v", err)
	}
}

// blockingAttacher blocks in Attach until released (a /proc read stuck in the kernel).
type blockingAttacher struct {
	inner   *fakeAttacher
	release chan struct{}
}

func (b *blockingAttacher) Attach(pid int) (AttachedProc, error) {
	<-b.release
	return b.inner.Attach(pid)
}

// Finding 1: a hanging process must not hang Adopt (and so Reconcile).
func TestAdoptGivesUpOnAHangingProcess(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	b := &blockingAttacher{inner: a.att, release: make(chan struct{})}
	a.rt.cfg.Attacher = b
	a.rt.cfg.AdoptTimeout = 50 * time.Millisecond
	start := time.Now()
	ok, err := a.rt.Adopt(context.Background(), a.job)
	if ok || err == nil {
		t.Fatalf("adopt = %v, %v, want a timeout error", ok, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("adopt took %s", time.Since(start))
	}
	assertLeaseHeld(t, a.lr)
	close(b.release) // the late result is closed, not adopted
	waitFor(t, p.isClosed)
	// A cancelled context ends it too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.rt.cfg.Attacher = a.att
	if ok, err := a.rt.Adopt(ctx, a.job); ok || err == nil {
		t.Fatalf("cancelled adopt = %v, %v", ok, err)
	}
}

// membershipAttacher drops the pid from the cgroup when it is attached: the pid
// number was recycled by a process of another cgroup.
type membershipAttacher struct {
	inner *fakeAttacher
	cg    *popCgroup
}

func (m *membershipAttacher) Attach(pid int) (AttachedProc, error) {
	p, err := m.inner.Attach(pid)
	m.cg.pids = nil
	return p, err
}

// Finding 2: the attached process must still be in the job's cgroup.
func TestAdoptRequiresCgroupMembershipAfterAttach(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	cg, _ := a.lr.pf.Create("job1", a.spec.Limits)
	a.rt.cfg.Attacher = &membershipAttacher{inner: a.att, cg: cg.(*popCgroup)}
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || !errors.Is(err, ErrNoAgent) {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	if !p.isClosed() {
		t.Fatal("handle must be closed")
	}
	assertLeaseHeld(t, a.lr)
}

// assertLeaseHeld: one lease taken and not released (the cgroup is populated).
func assertLeaseHeld(t *testing.T, lr *leaseRec) {
	t.Helper()
	if n, rel := lr.state(); n != 1 || rel[0] != 0 {
		t.Fatalf("the lease must be kept while the cgroup is populated: acquired %d releases %v", n, rel)
	}
}

// Finding 4: the live agent must use the config dir the job's account maps to.
func TestAdoptChecksAgentConfigDir(t *testing.T) {
	for name, environ := range map[string]string{"other dir": "/some/other/run-copy", "no environ": "skip"} {
		t.Run(name, func(t *testing.T) {
			a := newAdoptFixture(t)
			a.environ = environ
			p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
			ok, err := a.rt.Adopt(context.Background(), a.job)
			if ok || err == nil {
				t.Fatalf("adopt = %v, %v, want a mismatch error", ok, err)
			}
			if !p.isClosed() {
				t.Fatal("handle must be closed")
			}
			// The agent still runs: its run copy must not be given back.
			assertLeaseHeld(t, a.lr)
			a.rt.Reap()
			if a.rt.Alive(a.job) {
				t.Fatal("an untracked process must not count as alive")
			}
			assertLeaseHeld(t, a.lr)
			// Neither the session nor its lock stays held. The next start kills the
			// old tree first, and only then releases its lease.
			if err := a.rt.Start(context.Background(), a.job); err != nil {
				t.Fatalf("start after a refused adopt: %v", err)
			}
			ev := a.rec.get()
			if k, s := indexOf(ev, "kill"), indexOf(ev, "start"); k < 0 || s < k {
				t.Fatalf("the old tree must be killed before the start: %v", ev)
			}
			if n, rel := a.lr.state(); n != 2 || rel[0] != 1 || rel[1] != 0 {
				t.Fatalf("lease after restart: acquired %d releases %v", n, rel)
			}
		})
	}
}

func TestAdoptConfigDirWithoutLeases(t *testing.T) {
	a := newAdoptFixture(t)
	a.rt.cfg.Acquire = nil
	a.environ = "/elsewhere"
	a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || err == nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
}
