package notify

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

const debounce = 2 * time.Minute

// fakeAgents reports the jobs in exited as finished with status 0.
type fakeAgents struct{ exited map[string]bool }

func (f *fakeAgents) Observe(_ context.Context, j *job.Job) (supervisor.Observation, error) {
	done := f.exited[j.ID]
	return supervisor.Observation{ProcessAlive: !done, ExitedOK: done}, nil
}
func (f *fakeAgents) Start(_ context.Context, j *job.Job) error {
	delete(f.exited, j.ID)
	if j.Session == "" {
		j.Session = "session-" + j.ID
	}
	return nil
}
func (f *fakeAgents) Nudge(context.Context, *job.Job) error    { return nil }
func (f *fakeAgents) Restart(context.Context, *job.Job) error  { return nil }
func (f *fakeAgents) Handoff(context.Context, *job.Job) error  { return nil }
func (f *fakeAgents) Stop(context.Context, *job.Job) error     { return nil }
func (f *fakeAgents) CanResume(context.Context, *job.Job) bool { return true }

type wenv struct {
	t      *testing.T
	ctx    context.Context
	path   string
	clk    *clock.Fake
	st     *job.Store
	agents *fakeAgents
	sup    *supervisor.Supervisor
	w      *Waker
	max    int
}

func newWenv(t *testing.T, maxWakes int) *wenv {
	t.Helper()
	e := &wenv{t: t, ctx: context.Background(), path: filepath.Join(t.TempDir(), "jobs.db"),
		clk: clock.NewFake(time.Unix(1_800_000_000, 0).UTC()), agents: &fakeAgents{exited: map[string]bool{}}, max: maxWakes}
	e.open()
	t.Cleanup(func() { e.st.Close() })
	return e
}

// open (re)starts the daemon side on the same database.
func (e *wenv) open() {
	e.t.Helper()
	if e.st != nil {
		e.st.Close()
	}
	st, err := job.Open(e.path)
	if err != nil {
		e.t.Fatal(err)
	}
	e.st = st
	e.w = NewWaker(WakerConfig{Store: st, Clock: e.clk, Debounce: debounce, MaxWakes: e.max})
	e.sup = supervisor.New(supervisor.DefaultConfig(), st, e.clk, e.agents, e.agents, e.w)
}

func (e *wenv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *wenv) tick() {
	e.t.Helper()
	e.must(e.sup.Tick(e.ctx))
	e.must(e.w.Tick(e.ctx, e.sup))
}

func (e *wenv) submit(id, parent string) {
	e.t.Helper()
	_, err := e.sup.Submit(e.ctx, supervisor.Spec{ID: id, ParentID: parent})
	e.must(err)
	e.tick()
}

func (e *wenv) finish(id string) {
	e.t.Helper()
	e.agents.exited[id] = true
	e.tick()
}

func (e *wenv) get(id string) *job.Job {
	e.t.Helper()
	j, err := e.st.Get(e.ctx, id)
	e.must(err)
	return j
}

func (e *wenv) count(id, kind string) int {
	e.t.Helper()
	evs, err := e.st.Events(e.ctx, id)
	e.must(err)
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func (e *wenv) wantState(id string, s job.State) {
	e.t.Helper()
	if got := e.get(id).State; got != s {
		e.t.Fatalf("job %s is %s, want %s", id, got, s)
	}
}

func TestWakeDebouncesAndCoalesces(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.submit("a", "p")
	e.submit("b", "p")
	e.finish("p")
	e.wantState("p", job.Done)
	e.finish("a")
	e.clk.Advance(debounce - time.Second)
	e.finish("b")
	e.wantState("p", job.Done) // still inside the debounce of a
	e.clk.Advance(time.Second)
	e.tick()
	e.wantState("p", job.Queued)
	prompt := e.w.Prompt("p")
	for _, want := range []string{"a: running → done", "b: running → done", "swapos job tree p"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt misses %q:\n%s", want, prompt)
		}
	}
	e.tick() // starts the parent
	e.wantState("p", job.Running)
	if got := e.w.Prompt("p"); got != "" {
		t.Errorf("the wake prompt is for the first run only: %q", got)
	}
	if got := e.get("p").Session; got != "session-p" {
		t.Errorf("session %q", got)
	}
	e.finish("p")
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
	if n := e.count("p", job.EvWake); n != 1 {
		t.Fatalf("%d wakes", n)
	}
	// A later child wakes it again, with only the new events.
	e.submit("c", "p")
	e.finish("c")
	e.clk.Advance(debounce)
	e.tick()
	if p := e.w.Prompt("p"); !strings.Contains(p, "c: running → done") || strings.Contains(p, "a: running") {
		t.Fatalf("second prompt:\n%s", p)
	}
}

func TestDebounceStartsWhenTheParentFinishes(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.submit("a", "p")
	e.finish("a")
	e.clk.Advance(time.Hour)
	e.finish("p")
	e.wantState("p", job.Done)
	e.clk.Advance(debounce)
	e.tick()
	e.wantState("p", job.Queued)
}

func TestNoWakeWithoutAFinalChildEvent(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.finish("p")
	e.submit("a", "p") // queued → running only
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
}

func TestOverrunWakes(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	_, err := e.sup.Submit(e.ctx, supervisor.Spec{ID: "slow", ParentID: "p", ExpectedDuration: time.Minute})
	e.must(err)
	e.tick()
	e.finish("p")
	e.clk.Advance(3 * time.Minute)
	e.tick()
	e.wantState("slow", job.Overrun)
	e.clk.Advance(debounce)
	e.tick()
	e.wantState("p", job.Queued)
}

func TestMaxWakes(t *testing.T) {
	e := newWenv(t, 2)
	e.submit("p", "")
	e.finish("p")
	for i, id := range []string{"a", "b", "c", "d"} {
		e.submit(id, "p")
		e.finish(id)
		e.clk.Advance(debounce)
		e.tick()
		if i < 2 {
			e.wantState("p", job.Queued)
			e.tick()
			e.finish("p")
		}
		e.wantState("p", job.Done)
		e.tick() // a capped wake is recorded once, not every tick
	}
	if w, c := e.count("p", job.EvWake), e.count("p", job.EvWakeCapped); w != 2 || c != 2 {
		t.Fatalf("wakes %d, capped %d", w, c)
	}
}

func TestMaxWakesZeroNeverWakes(t *testing.T) {
	e := newWenv(t, 0)
	e.submit("p", "")
	e.finish("p")
	e.submit("a", "p")
	e.finish("a")
	e.clk.Advance(debounce)
	e.tick()
	e.wantState("p", job.Done)
	if e.count("p", job.EvWakeCapped) != 1 {
		t.Fatal("capped event missing")
	}
}

func TestNoWakeForFailedCancelledOrPausedParent(t *testing.T) {
	for _, st := range []job.State{job.Failed, job.Cancelled, job.Paused} {
		e := newWenv(t, 10)
		e.submit("p", "")
		e.submit("a", "p")
		switch st {
		case job.Cancelled:
			e.must(e.sup.Cancel(e.ctx, "p", "no"))
		case job.Paused:
			e.must(e.sup.Pause(e.ctx, "p", ""))
		case job.Failed:
			j := e.get("p")
			j.State = job.Failed
			e.must(e.st.Save(e.ctx, j))
		}
		e.finish("a")
		e.clk.Advance(time.Hour)
		e.tick()
		e.wantState("p", st)
		if err := e.sup.Wake(e.ctx, "p", job.Event{JobID: "p", Kind: job.EvWake}); err == nil {
			t.Errorf("%s: Wake must refuse", st)
		}
	}
}

// done middle job "p" below "root", with a child "a" still running.
func (e *wenv) middle() {
	e.t.Helper()
	e.submit("root", "")
	e.submit("mid", "root")
	e.submit("p", "mid")
	e.submit("a", "p")
	e.finish("p")
}

func (e *wenv) setState(id string, s job.State) {
	e.t.Helper()
	j := e.get(id)
	j.State = s
	e.must(e.st.Save(e.ctx, j))
}

func (e *wenv) childEnds() {
	e.t.Helper()
	e.finish("a")
	e.clk.Advance(debounce)
	e.tick()
}

func TestNoWakeBelowACancelledOrFailedAncestor(t *testing.T) {
	for _, st := range []job.State{job.Cancelled, job.Failed} {
		for _, ancestor := range []string{"mid", "root"} {
			e := newWenv(t, 10)
			e.middle()
			if st == job.Cancelled {
				e.must(e.sup.Cancel(e.ctx, ancestor, "user"))
			} else {
				e.setState(ancestor, st)
			}
			e.childEnds()
			e.wantState("p", job.Done)
			e.tick()
			if w, s := e.count("p", job.EvWake), e.count("p", job.EvWakeSuppressed); w != 0 || s != 1 {
				t.Fatalf("%s %s: wakes %d, suppressed %d", st, ancestor, w, s)
			}
			ids, err := e.st.WakeCandidates(e.ctx)
			e.must(err)
			if slices.Contains(ids, "p") {
				t.Errorf("%s %s: still a candidate", st, ancestor)
			}
			// A retried ancestor does not bring the suppressed wake back.
			e.setState(ancestor, job.Done)
			e.tick()
			if e.count("p", job.EvWake) != 0 {
				t.Errorf("%s %s: suppressed events woke the job", st, ancestor)
			}
		}
	}
}

func TestStoppedAncestorWinsOverPaused(t *testing.T) {
	e := newWenv(t, 10)
	e.middle()
	e.setState("mid", job.Paused)
	e.setState("root", job.Cancelled)
	e.childEnds()
	if e.count("p", job.EvWakeSuppressed) != 1 {
		t.Fatal("not suppressed")
	}
}

func TestWakeWaitsForAPausedAncestor(t *testing.T) {
	e := newWenv(t, 10)
	e.middle()
	e.must(e.sup.Pause(e.ctx, "root", ""))
	e.childEnds()
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
	if n := e.count("p", job.EvWakeSuppressed) + e.count("p", job.EvWakeCapped); n != 0 {
		t.Fatalf("%d events recorded for a paused ancestor", n)
	}
	e.must(e.sup.Resume(e.ctx, "root"))
	e.tick()
	e.wantState("p", job.Queued)
}

func TestNoWakeWhenTheAncestorsCannotBeChecked(t *testing.T) {
	for name, parent := range map[string]string{"missing": "ghost", "cycle": "loop", "self": "p"} {
		e := newWenv(t, 10)
		e.must(e.st.Save(e.ctx, &job.Job{ID: "loop", ParentID: "p", State: job.Done}))
		e.must(e.st.Save(e.ctx, &job.Job{ID: "p", ParentID: parent, State: job.Done, Session: "s"},
			job.Event{JobID: "p", At: e.clk.Now(), Kind: job.EvChild, Detail: "a: running → done: x"}))
		e.clk.Advance(time.Hour)
		if err := e.w.Tick(e.ctx, e.sup); err == nil {
			t.Errorf("%s: no error", name)
		}
		e.wantState("p", job.Done)
		if e.count("p", job.EvWake)+e.count("p", job.EvWakeSuppressed) != 0 {
			t.Errorf("%s: an event was recorded", name)
		}
	}
}

func TestNoWakeBelowATooDeepChain(t *testing.T) {
	for depth, want := range map[int]job.State{maxAncestors: job.Queued, maxAncestors + 1: job.Done} {
		e := newWenv(t, 10)
		parent := ""
		for i := range depth {
			id := fmt.Sprintf("a%d", i)
			e.must(e.st.Save(e.ctx, &job.Job{ID: id, ParentID: parent, State: job.Done}))
			parent = id
		}
		e.must(e.st.Save(e.ctx, &job.Job{ID: "p", ParentID: parent, State: job.Done, Session: "s"},
			job.Event{JobID: "p", At: e.clk.Now(), Kind: job.EvChild, Detail: "a: running → done: x"}))
		e.clk.Advance(time.Hour)
		err := e.w.Tick(e.ctx, e.sup)
		if (err != nil) != (want == job.Done) {
			t.Errorf("depth %d: %v", depth, err)
		}
		e.wantState("p", want)
	}
}

func TestParentCannotWakeItself(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.submit("a", "p")
	e.must(e.sup.Cancel(supervisor.WithActor(e.ctx, "p"), "a", "my reason"))
	e.finish("p")
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
	if e.count("p", job.EvChildSelf) != 1 {
		t.Fatal("the kill must still be on the timeline")
	}
	// A self-parented job in bad data: its own events never wake it.
	j := e.get("p")
	e.must(e.st.AddEvents(e.ctx, job.Event{JobID: j.ID, At: e.clk.Now(), Kind: job.EvChild, Detail: "p: running → done: x"}))
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
}

func TestWakeAfterDaemonRestart(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.submit("a", "p")
	e.finish("p")
	e.finish("a")
	e.open() // restart between the child event and the wake
	e.clk.Advance(debounce)
	e.tick()
	e.wantState("p", job.Queued)
	e.open() // restart between the wake and the start
	if !strings.Contains(e.w.Prompt("p"), "a: running → done") {
		t.Fatal("prompt lost over a restart")
	}
}

// A database from before the notifier must not wake its old parents.
func TestUpgradeDoesNotWakeOldParents(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("p", "")
	e.submit("a", "p")
	e.finish("p")
	e.finish("a")
	db, err := sql.Open("sqlite", e.path)
	e.must(err)
	_, err = db.Exec(`DROP TABLE meta`)
	e.must(err)
	e.must(db.Close())
	e.open()
	e.clk.Advance(time.Hour)
	e.tick()
	e.wantState("p", job.Done)
	// New events still count.
	e.submit("b", "p")
	e.finish("b")
	e.clk.Advance(debounce)
	e.tick()
	e.wantState("p", job.Queued)
	if p := e.w.Prompt("p"); strings.Contains(p, "a: running") || !strings.Contains(p, "b: running") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestNoWakeWithoutSession(t *testing.T) {
	e := newWenv(t, 10)
	e.must(e.st.Save(e.ctx, &job.Job{ID: "p", State: job.Done}))
	e.must(e.st.AddEvents(e.ctx, job.Event{JobID: "p", At: e.clk.Now(), Kind: job.EvChild, Detail: "a: running → done: x"}))
	e.clk.Advance(time.Hour)
	e.must(e.w.Tick(e.ctx, e.sup))
	e.wantState("p", job.Done)
}

func TestNotifications(t *testing.T) {
	e := newWenv(t, 10)
	e.submit("root", "")
	e.submit("kid", "root")
	e.finish("kid")
	e.finish("root")
	_, err := e.sup.Submit(e.ctx, supervisor.Spec{ID: "bad"})
	e.must(err)
	e.must(e.sup.Cancel(e.ctx, "bad", "x → paused: y"))
	e.must(e.st.AddEvents(e.ctx,
		job.Event{JobID: "root", Kind: job.EvWakeCapped, Detail: "upto=1 max_wakes=1"},
		job.Event{JobID: "root", Kind: job.EvState, Detail: "running → suspended_limit: usage limit"},
		job.Event{JobID: "root", Kind: job.EvState, Detail: "running → suspendedXlimit: not a state"},
		job.Event{JobID: "root", Kind: job.EvState, Detail: "running → paused: user says → done: no"},
		job.Event{JobID: "root", Kind: job.EvState, Detail: "running → overrun: late"},
		job.Event{JobID: "root", Kind: job.EvState, Detail: "running → failed: max runtime 4h exceeded"},
	))
	all, err := e.st.Notifications(e.ctx, 0, false, 100)
	e.must(err)
	var got []string
	for _, n := range all {
		got = append(got, n.JobID+" "+n.Detail)
	}
	want := []string{
		"root running → done: agent exited with status 0",
		"bad queued → cancelled: x → paused: y",
		"root upto=1 max_wakes=1",
		"root running → suspended_limit: usage limit",
		"root running → overrun: late",
		"root running → failed: max runtime 4h exceeded",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("notifications:\n%s", strings.Join(got, "\n"))
	}
	newest, err := e.st.Notifications(e.ctx, 0, true, 2)
	e.must(err)
	if len(newest) != 2 || newest[0].ID != all[4].ID || newest[1].ID != all[5].ID {
		t.Fatalf("newest: %+v", newest)
	}
	page, err := e.st.Notifications(e.ctx, all[0].ID, false, 2)
	e.must(err)
	if len(page) != 2 || page[0].ID != all[1].ID || page[1].ID != all[2].ID {
		t.Fatalf("page: %+v", page)
	}
}
