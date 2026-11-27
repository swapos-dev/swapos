package claude

// Reconcile with the real runtime and the real probe: only the cgroup, /proc, the
// process starter and the credential lease are fakes.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type reconcileFixture struct {
	*adoptFixture
	jobs *job.Store
	sup  *supervisor.Supervisor
	clk  *clock.Fake
}

func newReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	a := newAdoptFixture(t)
	st, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := clock.NewFake(time.Unix(1_800_000_000, 0).UTC())
	probe := NewProbe(ProbeConfig{
		Locate:    a.rt.Transcript,
		Alive:     func(j *job.Job) (bool, error) { return a.rt.Alive(j), nil },
		Stats:     a.rt.Stats,
		StoreRoot: a.store,
		Clock:     clk,
	})
	// Releases are recorded in the same event list as kills and starts.
	acquire := a.rt.cfg.Acquire
	a.rt.cfg.Acquire = func(ctx context.Context, account string) (string, func() error, error) {
		dir, release, err := acquire(ctx, account)
		if err != nil {
			return dir, release, err
		}
		return dir, func() error { a.rec.add("release"); return release() }, nil
	}
	return &reconcileFixture{adoptFixture: a, jobs: st, clk: clk,
		sup: supervisor.New(supervisor.DefaultConfig(), st, clk, probe, a.rt, nil)}
}

// running stores a job the earlier daemon left running.
func (f *reconcileFixture) running(t *testing.T, id, session string, reconciles int) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0).UTC()
	j := &job.Job{ID: id, Session: session, Account: "acct-a", State: job.Running,
		CreatedAt: now, StartedAt: now, LastProgress: now, ReconcileRestarts: reconciles}
	if err := f.jobs.Save(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}

// group returns the job's fake cgroup, set up so that a kill empties it.
func (f *reconcileFixture) cgroupOf(t *testing.T, id string) *popCgroup {
	t.Helper()
	cg, err := f.lr.pf.Create(id, f.spec.Limits)
	if err != nil {
		t.Fatal(err)
	}
	g := cg.(*popCgroup)
	g.onKill = func() {
		f.rec.add("killed:" + id)
		if !g.failWait.Load() {
			g.pop.Store(false)
			g.pidsMu.Lock()
			g.pids = nil
			g.pidsMu.Unlock()
		}
	}
	return g
}

func (f *reconcileFixture) get(t *testing.T, id string) (*job.Job, job.Event) {
	t.Helper()
	j, err := f.jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := f.jobs.Events(context.Background(), id)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %v %v", evs, err)
	}
	return j, evs[len(evs)-1]
}

func (f *reconcileFixture) starts() int {
	f.starter.mu.Lock()
	defer f.starter.mu.Unlock()
	return len(f.starter.specs)
}

type refusal struct {
	setup func(t *testing.T, f *reconcileFixture)
	want  string // part of the recorded adopt error
}

func refusals() map[string]refusal {
	return map[string]refusal{
		"config dir mismatch": {func(t *testing.T, f *reconcileFixture) {
			f.environ = "/some/other/run-copy"
			f.proc(t, 500, f.bin, f.agentArgs(adoptSession)...)
		}, "does not use the job's account config dir"},
		"proc timeout": {func(t *testing.T, f *reconcileFixture) {
			f.proc(t, 500, f.bin, f.agentArgs(adoptSession)...)
			b := &blockingAttacher{inner: f.att, release: make(chan struct{})}
			t.Cleanup(func() { close(b.release) })
			f.rt.cfg.Attacher = b
			f.rt.cfg.AdoptTimeout = 50 * time.Millisecond
		}, "took longer than"},
		"ambiguous": {func(t *testing.T, f *reconcileFixture) {
			f.proc(t, 500, f.bin, f.agentArgs(adoptSession)...)
			f.proc(t, 600, f.bin, f.agentArgs(adoptSession)...)
		}, "several processes"},
		"tools only": {func(t *testing.T, f *reconcileFixture) {
			f.proc(t, 501, "/bin/sleep", "sleep", "100")
		}, "no agent among the processes"},
	}
}

func TestReconcileRefusedAdoptionKillsAndRestarts(t *testing.T) {
	for name, c := range refusals() {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.running(t, "job1", adoptSession, 0)
			f.cgroupOf(t, "job1")
			c.setup(t, f)
			err := f.sup.Reconcile(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the adopt error must be returned for the log, got %v", err)
			}
			ev := f.rec.get()
			kill, start, rel := indexOf(ev, "killed:job1"), indexOf(ev, "start"), indexOf(ev, "release")
			if kill < 0 || start < kill || rel < kill || f.starts() != 1 {
				t.Fatalf("want kill, then one start and the release: %v", ev)
			}
			if n, r := f.lr.state(); n != 2 || r[0] != 1 || r[1] != 0 {
				t.Fatalf("leases: acquired %d releases %v", n, r)
			}
			j, last := f.get(t, "job1")
			if j.State != job.Running || j.ReconcileRestarts != 1 || last.Kind != job.EvReconciled ||
				!strings.Contains(last.Detail, c.want) {
				t.Fatalf("job %s reconciles %d event %+v", j.State, j.ReconcileRestarts, last)
			}
			if err := f.sup.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if f.starts() != 1 {
				t.Fatalf("a second agent was started: %v", f.rec.get())
			}
		})
	}
}

func TestReconcileRefusedAdoptionAtCapFails(t *testing.T) {
	for name, c := range refusals() {
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.running(t, "job1", adoptSession, supervisor.DefaultConfig().MaxReconcileRestarts)
			f.cgroupOf(t, "job1")
			c.setup(t, f)
			_ = f.sup.Reconcile(context.Background())
			j, _ := f.get(t, "job1")
			if j.State != job.Failed || !strings.Contains(j.Reason, c.want) {
				t.Fatalf("job %s %q", j.State, j.Reason)
			}
			ev := f.rec.get()
			kill, rel := indexOf(ev, "killed:job1"), indexOf(ev, "release")
			if kill < 0 || rel < kill || f.starts() != 0 {
				t.Fatalf("want kill then release, no start: %v", ev)
			}
			f.lr.waitReleased(t, 1)
		})
	}
}

// A kill that fails: nothing is started beside the old tree, nothing is nudged,
// the run copy stays, and the restart succeeds once the tree can be killed.
func TestReconcileKillFailureStartsNothing(t *testing.T) {
	f := newReconcileFixture(t)
	f.running(t, "job1", adoptSession, 0)
	g := f.cgroupOf(t, "job1")
	f.proc(t, 500, f.bin, f.agentArgs(adoptSession)...)
	f.proc(t, 600, f.bin, f.agentArgs(adoptSession)...)
	g.failWait.Store(true)
	if err := f.sup.Reconcile(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	f.rt.Reap()
	f.clk.Advance(supervisor.DefaultConfig().LaunchBackoff) // the failed restart backs off
	if err := f.sup.Tick(context.Background()); err == nil {
		t.Fatal("the restart must fail while the tree survives")
	}
	if f.starts() != 0 {
		t.Fatalf("started beside the old agent: %v", f.rec.get())
	}
	assertLeaseHeld(t, f.lr)
	g.failWait.Store(false)
	f.clk.Advance(2 * supervisor.DefaultConfig().LaunchBackoff)
	if err := f.sup.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev := f.rec.get()
	kill, start, rel := lastIndexOf(ev, "killed:job1"), indexOf(ev, "start"), indexOf(ev, "release")
	if f.starts() != 1 || start < 0 || rel < 0 || rel > start || kill < 0 {
		t.Fatalf("want the release between the successful kill and the start: %v", ev)
	}
	if n, r := f.lr.state(); n != 2 || r[0] != 1 || r[1] != 0 {
		t.Fatalf("leases: acquired %d releases %v", n, r)
	}
}

type failingStarter struct{}

func (failingStarter) Start(ProcSpec) (Process, error) { return nil, errors.New("no start") }

// No release (which may delete the account run copy) happens before every job of
// the pass has been adopted or killed.
func TestReconcileHoldsReleasesUntilThePassEnds(t *testing.T) {
	const other = "22222222-2222-4333-8444-555555555555"
	f := newReconcileFixture(t)
	f.rt.cfg.Starter = failingStarter{} // every restart fails and gives its lease back
	for i, s := range []string{adoptSession, other} {
		id := []string{"job1", "job2"}[i]
		f.running(t, id, s, 0)
		f.cgroupOf(t, id)
		f.job = &job.Job{ID: id}
		f.proc(t, 500+i, "/bin/sleep", "sleep", "100")
	}
	if err := f.sup.Reconcile(context.Background()); err == nil {
		t.Fatal("want errors")
	}
	ev := f.rec.get()
	first := indexOf(ev, "release")
	if first < 0 || first < lastIndexOf(ev, "killed:job1") || first < lastIndexOf(ev, "killed:job2") {
		t.Fatalf("a run copy was released during the pass: %v", ev)
	}
	_, r := f.lr.state()
	if !allOnce(r) {
		t.Fatalf("every lease released once after the pass: %v", r)
	}
}

// A lease of a job without a process record is not released while its cgroup is
// populated.
func TestNoRecordPopulatedCgroupKeepsLease(t *testing.T) {
	a := newAdoptFixture(t)
	a.proc(t, 501, "/bin/sleep", "sleep", "100")
	if _, err := a.rt.takeLease(context.Background(), "job1", "acct-a"); err != nil {
		t.Fatal(err)
	}
	a.rt.leaseSettled("job1")
	a.rt.Reap()
	assertLeaseHeld(t, a.lr)
	a.lr.pf.populate("job1", false)
	a.rt.Reap()
	a.lr.waitReleased(t, 1)
}

// The offset recorded at launch makes a result written while the daemon was down
// count.
func TestAdoptCountsResultWrittenWhileDown(t *testing.T) {
	for name, c := range map[string]struct {
		session string
		wantOK  bool
	}{"this run": {adoptSession, true}, "record of another session": {"other", false}} {
		t.Run(name, func(t *testing.T) {
			a := newAdoptFixture(t)
			dir := filepath.Join(a.logs, "job1")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			old := `{"type":"assistant"}` + "\n"
			result := `{"type":"result","subtype":"success","is_error":false}` + "\n"
			if err := os.WriteFile(filepath.Join(dir, "stdout.jsonl"), []byte(old+result), 0o600); err != nil {
				t.Fatal(err)
			}
			rec, _ := json.Marshal(runOffsetRecord{Session: c.session, Offset: int64(len(old))})
			if err := os.WriteFile(filepath.Join(dir, runOffsetFile), rec, 0o600); err != nil {
				t.Fatal(err)
			}
			p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
			if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
				t.Fatalf("adopt = %v, %v", ok, err)
			}
			p.finish()
			waitFor(t, func() bool { exited, _ := a.rt.Exit(a.job); return exited })
			if _, err := a.rt.Exit(a.job); (err == nil) != c.wantOK {
				t.Fatalf("exit error = %v", err)
			}
		})
	}
}

func TestLaunchRecordsRunOffset(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.logs, "job1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stdout.jsonl"), []byte("earlier run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if got := f.rt.runOffset("job1", j.Session); got != int64(len("earlier run\n")) {
		t.Fatalf("offset = %d", got)
	}
}
