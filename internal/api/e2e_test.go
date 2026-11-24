package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type okProbe struct{}

func (okProbe) Observe(context.Context, *job.Job) (supervisor.Observation, error) {
	return supervisor.Observation{ProcessAlive: true}, nil
}

type okRuntime struct{ stops int }

func (*okRuntime) Start(context.Context, *job.Job) error    { return nil }
func (*okRuntime) Nudge(context.Context, *job.Job) error    { return nil }
func (*okRuntime) Restart(context.Context, *job.Job) error  { return nil }
func (*okRuntime) Handoff(context.Context, *job.Job) error  { return nil }
func (r *okRuntime) Stop(context.Context, *job.Job) error   { r.stops++; return nil }
func (*okRuntime) CanResume(context.Context, *job.Job) bool { return true }

func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := shortDir(t)
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clk := clock.NewFake(time.Unix(1_800_000_000, 0).UTC())
	rt := &okRuntime{}
	sup := supervisor.New(supervisor.DefaultConfig(), st, clk, okProbe{}, rt, nil)

	l, err := Listen(filepath.Join(dir, "run", "swaposd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	logs := func(_ context.Context, id string, lines int) (string, error) {
		return "log of " + id + "\n", nil
	}
	go func() { done <- Serve(sctx, l, NewHandler(Combine(sup, st), logs, "test")) }()
	defer func() {
		stop()
		<-done
	}()

	c := NewClient(filepath.Join(dir, "run", "swaposd.sock"))
	defer c.Close()

	if h, err := c.Health(ctx); err != nil || h.Version != "test" {
		t.Fatalf("health = %+v, %v", h, err)
	}

	// submit
	v, err := c.Submit(ctx, SubmitRequest{ID: "root", Project: "demo", MaxRuntime: "4h",
		Spec: job.RunSpec{Dir: "/work", Prompt: "do it", AllowedTools: []string{"Read"}}})
	if err != nil || v.State != "queued" {
		t.Fatalf("submit = %+v, %v", v, err)
	}
	if _, err := c.Submit(ctx, SubmitRequest{ID: "child", ParentID: "root", Spec: job.RunSpec{Dir: "/work", Prompt: "sub"}}); err != nil {
		t.Fatal(err)
	}
	spec, err := st.Spec(ctx, "root")
	if err != nil || spec.Prompt != "do it" || len(spec.AllowedTools) != 1 {
		t.Fatalf("stored spec = %+v, %v", spec, err)
	}
	if _, err := c.Submit(ctx, SubmitRequest{ID: "root", Spec: job.RunSpec{Dir: "/work", Prompt: "x"}}); statusOf(err) != 409 {
		t.Fatalf("duplicate submit err = %v", err)
	}

	// The daemon's tick starts the queued jobs.
	if err := sup.Tick(ctx); err != nil {
		t.Fatal(err)
	}

	// ls
	all, err := c.List(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("ls = %+v, %v", all, err)
	}
	running, _ := c.List(ctx, "running")
	queued, _ := c.List(ctx, "queued")
	if len(running) != 2 || len(queued) != 0 {
		t.Fatalf("running=%d queued=%d", len(running), len(queued))
	}

	// show
	if v, err = c.Get(ctx, "root"); err != nil || v.State != "running" || v.Project != "demo" {
		t.Fatalf("get = %+v, %v", v, err)
	}
	evs, err := c.Events(ctx, "root")
	if err != nil || len(evs) < 2 {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	tree, err := c.Tree(ctx, "root")
	if err != nil || len(tree.Children) != 1 || tree.Children[0].Job.ID != "child" {
		t.Fatalf("tree = %+v, %v", tree, err)
	}
	if s, err := c.Logs(ctx, "root", 10); err != nil || s != "log of root\n" {
		t.Fatalf("logs = %q, %v", s, err)
	}

	// pause → resume → kill → retry
	if v, err = c.Pause(ctx, "root", "break"); err != nil || v.State != "paused" || v.Reason != "break" {
		t.Fatalf("pause = %+v, %v", v, err)
	}
	if rt.stops != 1 {
		t.Fatalf("pause must stop the process, stops=%d", rt.stops)
	}
	if err := sup.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ = c.Get(ctx, "root"); v.State != "paused" {
		t.Fatalf("Tick must leave paused jobs alone, state %s", v.State)
	}
	if _, err := c.Pause(ctx, "root", ""); statusOf(err) != 409 {
		t.Fatalf("second pause err = %v", err)
	}
	if v, err = c.Resume(ctx, "root"); err != nil || v.State != "queued" {
		t.Fatalf("resume = %+v, %v", v, err)
	}
	if err := sup.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err = c.Kill(ctx, "root", "enough"); err != nil || v.State != "cancelled" {
		t.Fatalf("kill = %+v, %v", v, err)
	}
	if _, err := c.Retry(ctx, "child"); statusOf(err) != 409 {
		t.Fatalf("retry of a running job err = %v", err)
	}
	if v, err = c.Retry(ctx, "root"); err != nil || v.State != "queued" {
		t.Fatalf("retry = %+v, %v", v, err)
	}

	// errors
	_, err = c.Get(ctx, "ghost")
	if statusOf(err) != 404 || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown job err = %v", err)
	}
	if _, err := c.Submit(ctx, SubmitRequest{ID: "bad id", Spec: job.RunSpec{Dir: "/w", Prompt: "p"}}); statusOf(err) != 400 {
		t.Fatalf("bad id err = %v", err)
	}
}

func statusOf(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

func TestClientNoDaemon(t *testing.T) {
	c := NewClient(filepath.Join(shortDir(t), "none.sock"))
	if _, err := c.Health(context.Background()); err == nil {
		t.Fatal("expected a connection error")
	}
}
