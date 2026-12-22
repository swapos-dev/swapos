package claude

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
)

// A limit entry and an unanswered tool call that an earlier run left at the end
// of the transcript say nothing about the current one.
func TestEntriesOfAnEarlierRunAreIgnored(t *testing.T) {
	e := newEnv(t)
	var started time.Time
	e.p.cfg.RunStartedAt = func(*job.Job) time.Time { return started }
	line := func(at time.Time, rest string) {
		appendTo(t, e.main, []byte(`{"timestamp":"`+at.Format(time.RFC3339Nano)+`",`+rest+"}\n"))
	}
	tool := `"type":"assistant","message":{"model":"claude-x","content":[{"type":"tool_use","id":"t1","name":"Bash"}]}`
	limit := `"type":"assistant","isApiErrorMessage":true,"error":"rate_limit","message":{"model":"<synthetic>","content":[]}`
	line(t0.Add(-time.Hour), tool)
	line(t0.Add(-time.Hour), limit)

	if o := e.observe(); !o.LimitHit || !o.ToolRunning {
		t.Fatalf("with an unknown run start everything counts: %+v", o)
	}
	started = t0.Add(-time.Minute)
	if o := e.observe(); o.LimitHit || o.ToolRunning || !o.ResetAt.IsZero() {
		t.Fatalf("an earlier run's entries count: %+v", o)
	}
	// An entry of this run, written just before the start was stamped.
	line(started.Add(-time.Second), limit)
	if o := e.observe(); !o.LimitHit || o.ToolRunning {
		t.Fatalf("this run's limit: %+v", o)
	}
}

type brokenCreate struct{ *fakeFactory }

func (brokenCreate) Create(string, cgroup.Limits) (Cgroup, error) {
	return nil, errors.New("limits cannot be applied")
}

// Cancelling a job that never ran must work and must not make a cgroup.
func TestStopOfAJobThatNeverRan(t *testing.T) {
	f := newFixture(t)
	f.rt.cfg.Cgroups = brokenCreate{f.cgs}
	if err := f.rt.Stop(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	if ev := f.rec.get(); len(ev) != 0 {
		t.Fatalf("events %v", ev)
	}
}

type viewingAccount struct {
	account      string
	contradicted bool
}

func (v *viewingAccount) Pick(context.Context, *job.Job) (string, bool) { return v.account, true }
func (v *viewingAccount) ConfigDir(string) string                       { return "/cfg" }
func (v *viewingAccount) LimitContradicted(string) bool                 { return v.contradicted }

// Before the reset time, the account a job was suspended on counts as free only
// when the picker has a view of its own that says so.
func TestCanResumeBeforeTheReset(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	now := time.Now()
	waiting := func(account string, reset time.Time) *job.Job {
		return &job.Job{ID: "job1", State: job.WaitingReset, Account: account, ResetAt: reset}
	}
	if f.rt.CanResume(ctx, waiting("acct-a", now.Add(5*time.Hour))) {
		t.Fatal("a static account has no view: the job must wait for the reset")
	}
	for _, reset := range []time.Time{{}, now.Add(-time.Hour)} {
		g := newFixture(t)
		if !g.rt.CanResume(ctx, waiting("acct-a", reset)) {
			t.Fatalf("reset %s: the job must be tried again", reset)
		}
	}
	if !f.rt.CanResume(ctx, &job.Job{ID: "other", Account: "acct-a"}) {
		t.Fatal("the claim of one job holds another back")
	}

	v := &viewingAccount{account: "b"}
	f.rt.cfg.Accounts = v
	if !f.rt.CanResume(ctx, waiting("acct-a", now.Add(5*time.Hour))) {
		t.Fatal("another account is free")
	}
	// Limited on b as well: neither is offered again on a pick alone.
	for _, acct := range []string{"b", "acct-a"} {
		v.account = acct
		if f.rt.CanResume(ctx, waiting("b", now.Add(6*time.Hour))) {
			t.Fatalf("account %s offered again without a reading", acct)
		}
	}
	v.contradicted = true
	if !f.rt.CanResume(ctx, waiting("b", now.Add(6*time.Hour))) {
		t.Fatal("a reading contradicts the claim")
	}
}
