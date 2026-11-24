package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type cliProbe struct{}

func (cliProbe) Observe(context.Context, *job.Job) (supervisor.Observation, error) {
	return supervisor.Observation{ProcessAlive: true}, nil
}

type cliRuntime struct{}

func (cliRuntime) Start(context.Context, *job.Job) error    { return nil }
func (cliRuntime) Nudge(context.Context, *job.Job) error    { return nil }
func (cliRuntime) Restart(context.Context, *job.Job) error  { return nil }
func (cliRuntime) Handoff(context.Context, *job.Job) error  { return nil }
func (cliRuntime) Stop(context.Context, *job.Job) error     { return nil }
func (cliRuntime) CanResume(context.Context, *job.Job) bool { return true }

func TestSocketPathPrecedence(t *testing.T) {
	t.Setenv("SWAPOS_SOCKET", "/env/s.sock")
	if got := socketPath("/flag/s.sock"); got != "/flag/s.sock" {
		t.Fatalf("flag must win: %s", got)
	}
	if got := socketPath(""); got != "/env/s.sock" {
		t.Fatalf("env: %s", got)
	}
	t.Setenv("SWAPOS_SOCKET", "")
	if got := socketPath(""); got != api.DefaultSocket() {
		t.Fatalf("default: %s", got)
	}
}

func TestJobCLIAgainstDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "swcli")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sup := supervisor.New(supervisor.DefaultConfig(), st, clock.NewFake(time.Unix(1_800_000_000, 0).UTC()),
		cliProbe{}, cliRuntime{}, nil)
	sock := filepath.Join(dir, "d.sock")
	l, err := api.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	logs := func(context.Context, string, int) (string, error) { return "hello log\n", nil }
	go func() { done <- api.Serve(ctx, l, api.NewHandler(api.Combine(sup, st), logs, "t")) }()
	defer func() { stop(); <-done }()

	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := runJob(append(args, "--socket", sock), &o, &e)
		return code, o.String(), e.String()
	}
	ok := func(args ...string) string {
		t.Helper()
		code, o, e := run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", args, code, e)
		}
		return o
	}

	if out := ok("submit", "--id", "r1", "--dir", dir, "--prompt", "go", "--allowed-tools", "Read, Grep"); strings.TrimSpace(out) != "r1" {
		t.Fatalf("submit printed %q", out)
	}
	if spec, _ := st.Spec(ctx, "r1"); spec.Dir != dir || len(spec.AllowedTools) != 2 || spec.AllowedTools[1] != "Grep" {
		t.Fatalf("spec = %+v", spec)
	}
	ok("submit", "--id", "c1", "--parent", "r1", "--dir", dir, "--prompt", "sub")
	if code, _, e := run("submit", "--dir", dir); code != 2 || !strings.Contains(e, "--prompt") {
		t.Fatalf("missing prompt: %d %q", code, e)
	}
	if code, _, e := run("submit", "--id", "r1", "--dir", dir, "--prompt", "dup"); code != 1 || !strings.Contains(e, "already exists") {
		t.Fatalf("duplicate: %d %q", code, e)
	}

	out := ok("ls")
	if !strings.HasPrefix(out, "ID") || !strings.Contains(out, "r1") || !strings.Contains(out, "queued") {
		t.Fatalf("ls:\n%s", out)
	}
	if out := ok("ls", "--state", "running"); strings.Contains(out, "r1") {
		t.Fatalf("filter:\n%s", out)
	}
	if out := ok("ls", "--json"); !strings.Contains(out, `"id": "r1"`) {
		t.Fatalf("ls --json:\n%s", out)
	}
	if out := ok("show", "r1"); !strings.Contains(out, "state:") || !strings.Contains(out, "submitted") {
		t.Fatalf("show:\n%s", out)
	}
	if out := ok("show", "r1", "--json"); !strings.Contains(out, `"events"`) {
		t.Fatalf("show --json (flag after id):\n%s", out)
	}
	if out := ok("logs", "r1", "-n", "5"); out != "hello log\n" {
		t.Fatalf("logs: %q", out)
	}
	if out := ok("tree", "r1"); !strings.Contains(out, "└─ c1") {
		t.Fatalf("tree:\n%s", out)
	}
	if out := ok("pause", "r1", "--reason", "x"); strings.TrimSpace(out) != "r1: paused" {
		t.Fatalf("pause: %q", out)
	}
	if out := ok("resume", "r1"); strings.TrimSpace(out) != "r1: queued" {
		t.Fatalf("resume: %q", out)
	}
	if out := ok("kill", "r1"); strings.TrimSpace(out) != "r1: cancelled" {
		t.Fatalf("kill: %q", out)
	}
	if out := ok("retry", "r1"); strings.TrimSpace(out) != "r1: queued" {
		t.Fatalf("retry: %q", out)
	}
	if code, _, e := run("retry", "r1"); code != 1 || !strings.Contains(e, "queued") {
		t.Fatalf("retry refusal: %d %q", code, e)
	}
	if code, _, e := run("show", "ghost"); code != 1 || !strings.Contains(e, "not found") {
		t.Fatalf("unknown: %d %q", code, e)
	}
	if code, _, _ := run("show"); code != 2 {
		t.Fatalf("show without id: %d", code)
	}
}

func TestJobCLINoDaemonAndUsage(t *testing.T) {
	var o, e bytes.Buffer
	if code := runJob([]string{"ls", "--socket", filepath.Join(t.TempDir(), "x.sock")}, &o, &e); code != 1 ||
		!strings.Contains(e.String(), "swaposd") {
		t.Fatalf("no daemon: %d %q", code, e.String())
	}
	e.Reset()
	if code := runJob(nil, &o, &e); code != 2 {
		t.Fatalf("no args: %d", code)
	}
	if code := runJob([]string{"bogus"}, &o, &e); code != 2 {
		t.Fatalf("bogus: %d", code)
	}
}
