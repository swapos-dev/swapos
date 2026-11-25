package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

func (e *env) reconcile() {
	e.t.Helper()
	if err := e.sup.Reconcile(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) get(id string) *job.Job {
	e.t.Helper()
	j, err := e.store.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func TestReconcileRestartDoesNotCountAsRestart(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	e.reconcile()
	j := e.get("a")
	if j.Restarts != 0 || j.ReconcileRestarts != 1 || j.State != job.Running {
		t.Fatalf("restarts=%d reconcile=%d state=%s", j.Restarts, j.ReconcileRestarts, j.State)
	}
	evs, _ := e.store.Events(e.ctx, "a")
	last := evs[len(evs)-1]
	if last.Kind != job.EvReconciled || !strings.HasPrefix(last.Detail, "reconcile restart 1:") {
		t.Fatalf("last event = %+v", last)
	}
}

func TestMaxRestartsUnaffectedByReconcileRestarts(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	e.reconcile()
	e.reconcile()
	max := e.sup.cfg.MaxRestarts
	for i := 1; i <= max; i++ {
		e.tick()
		if e.state("a") != job.Running || e.get("a").Restarts != i {
			t.Fatalf("round %d: %s restarts=%d", i, e.state("a"), e.get("a").Restarts)
		}
	}
	e.tick()
	if e.state("a") != job.Failed || !strings.Contains(e.get("a").Reason, "agent exited non-zero") {
		t.Fatalf("want failed by MaxRestarts, got %s %q", e.state("a"), e.get("a").Reason)
	}
}

func TestReconcileCrashLoopFailsJob(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	max := e.sup.cfg.MaxReconcileRestarts
	if max != 5 {
		t.Fatalf("default = %d", max)
	}
	for i := 1; i <= max; i++ {
		e.clk.Advance(time.Minute)
		e.reconcile()
		if e.state("a") != job.Running || e.get("a").ReconcileRestarts != i {
			t.Fatalf("round %d: %s %d", i, e.state("a"), e.get("a").ReconcileRestarts)
		}
	}
	stops := e.rt.count("stop")
	e.reconcile()
	j := e.get("a")
	if j.State != job.Failed || j.Reason != "crash loop: no progress across 5 daemon restarts" {
		t.Fatalf("state=%s reason=%q", j.State, j.Reason)
	}
	if e.rt.count("stop") != stops+1 || e.rt.count("restart") != max || j.Restarts != 0 {
		t.Fatalf("calls=%v restarts=%d", e.rt.calls, j.Restarts)
	}
}

func TestProgressResetsReconcileRestarts(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	for i := 0; i < 4; i++ {
		e.clk.Advance(time.Minute)
		e.reconcile()
	}
	if n := e.get("a").ReconcileRestarts; n != 4 {
		t.Fatalf("reconcile restarts = %d", n)
	}
	e.clk.Advance(time.Minute)
	e.obs("a").LastProgress = e.clk.Now() // progress after the last restart
	e.clk.Advance(time.Second)
	e.tick()
	if n := e.get("a").ReconcileRestarts; n != 0 {
		t.Fatalf("progress should reset the counter, got %d", n)
	}
	// Five more reconcile restarts are allowed again.
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	for i := 0; i < 5; i++ {
		e.clk.Advance(time.Minute)
		e.reconcile()
	}
	if e.state("a") != job.Running {
		t.Fatalf("state = %s", e.state("a"))
	}
}

func TestTerminalStateResetsReconcileRestarts(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	e.reconcile()
	if err := e.sup.Cancel(e.ctx, "a", "test"); err != nil {
		t.Fatal(err)
	}
	if n := e.get("a").ReconcileRestarts; n != 0 {
		t.Fatalf("terminal state should reset counter, got %d", n)
	}
}
