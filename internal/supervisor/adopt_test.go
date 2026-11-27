package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

// adoptRuntime is a fakeRuntime that can adopt.
type adoptRuntime struct {
	*fakeRuntime
	adopted bool
	err     error
}

func (r *adoptRuntime) Adopt(_ context.Context, j *job.Job) (bool, error) {
	r.calls = append(r.calls, "adopt:"+j.ID)
	return r.adopted, r.err
}

func adoptEnv(t *testing.T, art *adoptRuntime) *env {
	e := newEnv(t)
	art.fakeRuntime = e.rt
	e.sup.rt = art
	return e
}

func TestReconcileAdoptsRunningAgent(t *testing.T) {
	e := adoptEnv(t, &adoptRuntime{adopted: true})
	e.submit(Spec{ID: "a"})
	e.probe.obs["a"] = &Observation{ProcessAlive: false}
	e.reconcile()
	j := e.get("a")
	if j.State != job.Running || j.Restarts != 0 || j.ReconcileRestarts != 0 {
		t.Fatalf("state=%s restarts=%d reconcile=%d", j.State, j.Restarts, j.ReconcileRestarts)
	}
	if e.rt.count("restart") != 0 || e.rt.count("stop") != 0 {
		t.Fatalf("calls %v", e.rt.calls)
	}
	evs, _ := e.store.Events(e.ctx, "a")
	if last := evs[len(evs)-1]; last.Kind != job.EvAdopted {
		t.Fatalf("last event %+v", last)
	}
}

func TestReconcileAdoptFailureRestarts(t *testing.T) {
	cases := map[string]*adoptRuntime{
		"none":  {},
		"error": {err: errors.New("several processes")},
	}
	for name, art := range cases {
		t.Run(name, func(t *testing.T) {
			e := adoptEnv(t, art)
			e.submit(Spec{ID: "a"})
			// With a refusal the probe would say "alive" (processes left in the
			// cgroup) and must not be asked; with nothing left it is asked first.
			e.probe.obs["a"] = &Observation{ProcessAlive: art.err != nil}
			err := e.sup.Reconcile(e.ctx)
			if (art.err == nil) != (err == nil) || (err != nil && !errors.Is(err, art.err)) {
				t.Fatalf("reconcile error = %v", err)
			}
			j := e.get("a")
			if j.ReconcileRestarts != 1 || e.rt.count("restart") != 1 {
				t.Fatalf("reconcile=%d calls %v", j.ReconcileRestarts, e.rt.calls)
			}
			evs, _ := e.store.Events(e.ctx, "a")
			last := evs[len(evs)-1]
			if last.Kind != job.EvReconciled || (name == "error" && !strings.Contains(last.Detail, "several processes")) {
				t.Fatalf("last event %+v", last)
			}
		})
	}
}

func TestReconcileAliveJobIsLeftAlone(t *testing.T) {
	e := adoptEnv(t, &adoptRuntime{err: fmt.Errorf("busy: %w", ErrTracked)})
	e.submit(Spec{ID: "a"})
	e.reconcile() // probe says alive
	if e.rt.count("restart") != 0 || e.get("a").ReconcileRestarts != 0 {
		t.Fatalf("calls %v", e.rt.calls)
	}
}

// orderProbe records its calls in the runtime's call list.
type orderProbe struct {
	Probe
	rt *fakeRuntime
}

func (p orderProbe) Observe(ctx context.Context, j *job.Job) (Observation, error) {
	p.rt.calls = append(p.rt.calls, "observe:"+j.ID)
	return p.Probe.Observe(ctx, j)
}

// A failed adoption at the restart cap stops (kills) the job and records why.
func TestReconcileAdoptFailureAtCapFails(t *testing.T) {
	e := adoptEnv(t, &adoptRuntime{err: errors.New("several processes")})
	e.submit(Spec{ID: "a"})
	j := e.get("a")
	j.ReconcileRestarts = e.sup.cfg.MaxReconcileRestarts
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	_ = e.sup.Reconcile(e.ctx)
	j = e.get("a")
	if j.State != job.Failed || !strings.Contains(j.Reason, "several processes") || e.rt.count("stop") != 1 {
		t.Fatalf("state=%s reason=%q calls %v", j.State, j.Reason, e.rt.calls)
	}
}

// Observe feeds the account pool: it must not run for an adopted job, nor after
// a refused adoption. With nothing left of the job (no refusal) it runs before
// the restart, so that a usage limit the agent hit is recorded first.
func TestReconcileAdoptsBeforeObserving(t *testing.T) {
	e := adoptEnv(t, &adoptRuntime{adopted: true})
	e.submit(Spec{ID: "a"})
	e.sup.probe = orderProbe{Probe: e.probe, rt: e.rt}
	e.rt.calls = nil
	e.reconcile()
	if e.rt.count("observe") != 0 || e.rt.count("adopt") != 1 {
		t.Fatalf("calls %v", e.rt.calls)
	}
	e2 := adoptEnv(t, &adoptRuntime{})
	e2.submit(Spec{ID: "a"})
	e2.sup.probe = orderProbe{Probe: e2.probe, rt: e2.rt}
	e2.probe.obs["a"] = &Observation{ProcessAlive: false, LimitHit: true}
	e2.rt.calls = nil
	e2.reconcile()
	if got := strings.Join(e2.rt.calls, " "); got != "adopt:a observe:a restart:a" {
		t.Fatalf("calls %v", got)
	}
	e3 := adoptEnv(t, &adoptRuntime{err: errors.New("several processes")})
	e3.submit(Spec{ID: "a"})
	e3.sup.probe = orderProbe{Probe: e3.probe, rt: e3.rt}
	e3.rt.calls = nil
	_ = e3.sup.Reconcile(e3.ctx)
	if got := strings.Join(e3.rt.calls, " "); got != "adopt:a restart:a" {
		t.Fatalf("calls %v", got)
	}
}

// cancellingRuntime ends the context inside Adopt (a daemon shutdown).
type cancellingRuntime struct {
	*adoptRuntime
	cancel context.CancelFunc
}

func (r cancellingRuntime) Adopt(ctx context.Context, j *job.Job) (bool, error) {
	_, _ = r.adoptRuntime.Adopt(ctx, j)
	r.cancel()
	return false, ctx.Err()
}

func TestReconcileInterruptedRestartsAndStopsNothing(t *testing.T) {
	art := &adoptRuntime{}
	e := adoptEnv(t, art)
	e.submit(Spec{ID: "a"})
	e.submit(Spec{ID: "b"})
	j := e.get("b")
	j.ReconcileRestarts = e.sup.cfg.MaxReconcileRestarts
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.sup.rt = cancellingRuntime{art, cancel}
	e.rt.calls = nil
	if err := e.sup.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcile = %v", err)
	}
	if got := strings.Join(e.rt.calls, " "); got != "adopt:a" || e.state("b") != job.Running {
		t.Fatalf("calls %v state %s", got, e.state("b"))
	}
}

func TestReconcileLeavesAJobHeldElsewhere(t *testing.T) {
	e := adoptEnv(t, &adoptRuntime{err: fmt.Errorf("busy: %w", ErrHeldElsewhere)})
	e.submit(Spec{ID: "a"})
	j := e.get("a")
	j.ReconcileRestarts = e.sup.cfg.MaxReconcileRestarts
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	e.rt.calls = nil
	if err := e.sup.Reconcile(e.ctx); !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("reconcile = %v", err)
	}
	if got := strings.Join(e.rt.calls, " "); got != "adopt:a" || e.state("a") != job.Running {
		t.Fatalf("calls %v state %s", got, e.state("a"))
	}
}
