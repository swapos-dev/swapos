package supervisor

import (
	"errors"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

func TestSubmitWithSpecSavesBoth(t *testing.T) {
	e := newEnv(t)
	rs := job.RunSpec{Dir: "/w", Prompt: "go", Model: "m"}
	if _, err := e.sup.SubmitWithSpec(e.ctx, Spec{ID: "a"}, rs); err != nil {
		t.Fatal(err)
	}
	got, err := e.store.Spec(e.ctx, "a")
	if err != nil || got.Prompt != "go" || got.Dir != "/w" {
		t.Fatalf("spec = %+v, %v", got, err)
	}
	if e.state("a") != job.Queued {
		t.Fatal("job must be queued")
	}
	if _, err := e.sup.SubmitWithSpec(e.ctx, Spec{ID: "a"}, job.RunSpec{Prompt: "other"}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate err = %v", err)
	}
	if got, _ := e.store.Spec(e.ctx, "a"); got.Prompt != "go" {
		t.Fatal("duplicate submit must not overwrite the spec")
	}
	if _, err := e.sup.SubmitWithSpec(e.ctx, Spec{}, rs); err == nil {
		t.Fatal("empty id must fail")
	}
}

func TestPauseResume(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.obs("a")

	if err := e.sup.Pause(e.ctx, "a", ""); err != nil {
		t.Fatal(err)
	}
	if e.state("a") != job.Paused || e.rt.count("stop") != 1 {
		t.Fatalf("state=%s stops=%d", e.state("a"), e.rt.count("stop"))
	}
	if !e.nt.has("paused by user") {
		t.Errorf("parent should hear about the pause: %v", e.nt.got)
	}

	// Paused jobs are ignored by Tick, however long they sit there.
	calls := len(e.rt.calls)
	e.step(48 * time.Hour)
	if e.state("a") != job.Paused || len(e.rt.calls) != calls {
		t.Fatalf("Tick touched a paused job: %s %v", e.state("a"), e.rt.calls[calls:])
	}
	// Pausing twice is refused.
	if err := e.sup.Pause(e.ctx, "a", "again"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second pause err = %v", err)
	}

	if err := e.sup.Resume(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if e.state("a") != job.Queued {
		t.Fatalf("resume → %s", e.state("a"))
	}
	e.tick()
	if e.state("a") != job.Running || e.rt.count("start") != 2 {
		t.Fatalf("state=%s starts=%d", e.state("a"), e.rt.count("start"))
	}
	// The 48 h on hold do not count as runtime: no max-runtime kill right away.
	e.obs("a").LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.state("a") != job.Running {
		t.Fatalf("job should still run, is %s", e.state("a"))
	}
}

func TestPauseQueuedJob(t *testing.T) {
	e := newEnv(t)
	if _, err := e.sup.Submit(e.ctx, Spec{ID: "q"}); err != nil {
		t.Fatal(err)
	}
	if err := e.sup.Pause(e.ctx, "q", "hold"); err != nil {
		t.Fatal(err)
	}
	if e.state("q") != job.Paused || e.rt.count("stop") != 1 {
		t.Fatalf("state=%s stops=%d", e.state("q"), e.rt.count("stop"))
	}
	e.tick()
	if e.rt.count("start") != 0 {
		t.Fatal("paused queued job must not start")
	}
}

func TestPauseRefusals(t *testing.T) {
	e := newEnv(t)
	if err := e.sup.Pause(e.ctx, "ghost", ""); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("unknown id err = %v", err)
	}
	e.submit(Spec{ID: "a"})
	if err := e.sup.Cancel(e.ctx, "a", "x"); err != nil {
		t.Fatal(err)
	}
	if err := e.sup.Pause(e.ctx, "a", ""); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("pause cancelled err = %v", err)
	}
	if err := e.sup.Resume(e.ctx, "a"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("resume cancelled err = %v", err)
	}
}

func TestCancelPausedAndRefuseFinished(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a"})
	e.obs("a")
	if err := e.sup.Pause(e.ctx, "a", ""); err != nil {
		t.Fatal(err)
	}
	stops := e.rt.count("stop")
	if err := e.sup.Cancel(e.ctx, "a", "kill"); err != nil {
		t.Fatal(err)
	}
	if e.state("a") != job.Cancelled || e.rt.count("stop") != stops+1 {
		t.Fatalf("state=%s stops=%d (was %d): cancel must make sure nothing runs", e.state("a"), e.rt.count("stop"), stops)
	}
	if err := e.sup.Cancel(e.ctx, "a", "again"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("cancel twice err = %v", err)
	}
	if err := e.sup.Cancel(e.ctx, "ghost", ""); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("cancel unknown err = %v", err)
	}
}

func TestRetryKeepsSessionResetsCounters(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", Session: "sess-1"})
	e.obs("a")
	j, _ := e.store.Get(e.ctx, "a")
	j.Restarts, j.Nudges, j.ExpectedNotified = 3, 2, true
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	if err := e.sup.Cancel(e.ctx, "a", "kill"); err != nil {
		t.Fatal(err)
	}

	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	j, _ = e.store.Get(e.ctx, "a")
	if j.State != job.Queued || j.Session != "sess-1" || j.Restarts != 0 || j.Nudges != 0 ||
		j.ExpectedNotified || !j.FinishedAt.IsZero() || !j.StartedAt.IsZero() {
		t.Fatalf("after retry: %+v", j)
	}
	e.tick()
	if e.state("a") != job.Running {
		t.Fatalf("retried job should start, is %s", e.state("a"))
	}
}

func TestRetryFromFailed(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", MaxRuntime: time.Minute})
	e.obs("a")
	e.step(2 * time.Minute)
	if e.state("a") != job.Failed {
		t.Fatalf("want failed, is %s", e.state("a"))
	}
	if err := e.sup.Retry(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.obs("a").LastProgress = e.clk.Now()
	e.step(10 * time.Second)
	if e.state("a") != job.Running {
		t.Fatalf("retried job must get a fresh runtime budget, is %s", e.state("a"))
	}
}

func TestRetryRefusals(t *testing.T) {
	e := newEnv(t)
	if err := e.sup.Retry(e.ctx, "ghost"); !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("unknown id err = %v", err)
	}
	e.submit(Spec{ID: "a"})
	err := e.sup.Retry(e.ctx, "a")
	if !errors.Is(err, ErrInvalidState) {
		t.Fatalf("retry running err = %v", err)
	}
	if e.state("a") != job.Running {
		t.Fatal("refused retry must not change the job")
	}
	// Done jobs cannot be retried either.
	j, _ := e.store.Get(e.ctx, "a")
	if _, err := j.Transition(job.Done, "ok", e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := e.sup.Retry(e.ctx, "a"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("retry done err = %v", err)
	}
}
