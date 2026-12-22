package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type rig struct {
	cfg    *Config
	cancel context.CancelFunc
	done   chan error
	logs   *syncBuf
	client *api.Client
	argsF  string
}

// fakeClaude writes a shell script that records its argv and SWAPOS_* env, then
// exits with the given status.
func fakeClaude(t *testing.T, dir string, exit int) (bin, argsFile string) {
	t.Helper()
	argsFile = filepath.Join(dir, "args.txt")
	bin = filepath.Join(dir, "claude")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\nenv | grep '^SWAPOS_' >> %s\necho '{\"type\":\"result\"}'\nexit %d\n",
		argsFile, argsFile, exit)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func start(t *testing.T, withAccount bool, exit int) *rig {
	t.Helper()
	return startWith(t, exit, func(cfg *Config, work string) {
		if withAccount {
			cfg.Account = Account{Name: "acct", ConfigDir: filepath.Join(work, "claude-config")}
		}
	})
}

// startWith starts a daemon on temp dirs; mut adjusts the config before it is
// validated (work is the test's temp dir).
func startWith(t *testing.T, exit int, mut func(cfg *Config, work string)) *rig {
	t.Helper()
	work := t.TempDir()
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	bin, argsF := fakeClaude(t, work, exit)

	cfg := Defaults()
	cfg.StateDir = filepath.Join(work, "state")
	cfg.Socket = filepath.Join(short, "s.sock")
	cfg.Tick = 50 * time.Millisecond
	cfg.ClaudeBinary = bin
	cfg.SwaposBinary = "/usr/bin/swapos"
	cfg.CgroupRoot = CgroupOff
	cfg.AccountsFile = filepath.Join(work, "no-accounts.yaml") // static mode; never look at /etc
	mut(&cfg, work)
	if err := cfg.resolve(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	r := &rig{cfg: &cfg, cancel: cancel, done: make(chan error, 1), logs: logs, client: api.NewClient(cfg.Socket), argsF: argsF}
	go func() { r.done <- Run(ctx, &cfg, slog.New(slog.NewJSONHandler(logs, nil))) }()
	t.Cleanup(func() { cancel(); r.client.Close() })

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := r.client.Health(ctx); err == nil {
			waitJobSocketServing(t, logs, r.done)
			return r
		}
		select {
		case err := <-r.done:
			t.Fatalf("daemon exited early: %v\n%s", err, logs)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never answered\n%s", logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The rig is returned only when the daemon is fully up (see waitJobSocketServing):
// a test body that creates directories or files must not run beside the umask change
// of the job socket's creation.
func TestRigReturnsOnlyWhenTheJobSocketIsServing(t *testing.T) {
	for i := 0; i < 15; i++ {
		r := startWith(t, 0, func(*Config, string) {})
		if !strings.Contains(r.logs.String(), `"serving job socket"`) {
			t.Fatalf("round %d: the daemon is still opening its job socket\n%s", i, r.logs)
		}
		// what a test creates now has the mode it asks for
		d, err := os.MkdirTemp(t.TempDir(), "m")
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("round %d: new directory has mode %v (%v): the umask was changed under the test", i, fi, err)
		}
		r.shutdown(t)
	}
}

// waitJobSocketServing waits until the daemon has opened its job socket. The admin
// socket answers first, and api.ListenWith changes the umask of the whole process
// while it creates a socket: a test that made a directory or a file in that moment
// (the job's working dir, a script) would get it without the owner's execute bit,
// and the job would fail to start with "fork/exec ...: permission denied". The log
// line is written after ListenWith has restored the umask.
func waitJobSocketServing(t *testing.T, logs *syncBuf, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), `"serving job socket"`) {
		select {
		case err := <-done:
			t.Fatalf("daemon exited early: %v\n%s", err, logs)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job socket never came up\n%s", logs)
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *rig) submit(t *testing.T, id string) {
	t.Helper()
	_, err := r.client.Submit(context.Background(), api.SubmitRequest{ID: id, Spec: job.RunSpec{Dir: t.TempDir(), Prompt: "-hello"}})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *rig) waitState(t *testing.T, id string, want ...string) api.JobView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		v, err := r.client.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if v.State == w {
				return v
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s stuck in %s, want %v\n%s", id, v.State, want, r.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *rig) shutdown(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func TestJobRunsToDone(t *testing.T) {
	r := start(t, true, 0)
	r.submit(t, "j1")
	v := r.waitState(t, "j1", "done")
	if v.Account != "acct" || v.Session == "" {
		t.Errorf("view = %+v", v)
	}
	evs, err := r.client.Events(context.Background(), "j1")
	if err != nil || len(evs) < 3 {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	if !strings.Contains(strings.Join(kinds, " "), job.EvState) {
		t.Errorf("event kinds %v", kinds)
	}

	got, err := os.ReadFile(r.argsF)
	if err != nil {
		t.Fatal(err)
	}
	out := string(got)
	for _, want := range []string{
		"--settings", `"PreToolUse"`, "/usr/bin/swapos hook posttooluse", "--session-id", "-hello",
		"SWAPOS_STATE_DIR=" + r.cfg.StateDir, "SWAPOS_SOCKET=" + r.cfg.EffectiveJobSocket(),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("claude invocation lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(r.logs.String(), "cgroups disabled: restarts cannot kill orphaned tools") {
		t.Errorf("missing cgroup warning:\n%s", r.logs)
	}
	if _, err := r.client.Logs(context.Background(), "j1", 10); err != nil {
		t.Errorf("logs route: %v", err)
	}
}

func TestFailedExitIsRestartedThenFailed(t *testing.T) {
	r := start(t, true, 3)
	r.submit(t, "j2")
	v := r.waitState(t, "j2", "failed") // never "done"; restarts are capped
	if v.Restarts < 1 {
		t.Errorf("want restarts before failing: %+v", v)
	}
}

func TestNoAccountKeepsJobsQueued(t *testing.T) {
	r := start(t, false, 0)
	r.submit(t, "j3")
	time.Sleep(600 * time.Millisecond) // ~12 ticks
	v, err := r.client.Get(context.Background(), "j3")
	if err != nil || v.State != "queued" {
		t.Fatalf("job = %+v, %v", v, err)
	}
	if n := strings.Count(r.logs.String(), "jobs are waiting: no account available"); n != 1 {
		t.Errorf("no-account warning logged %d times, want once\n%s", n, r.logs)
	}
	if _, err := os.Stat(r.argsF); err == nil {
		t.Error("claude must not run without an account")
	}
}

func TestShutdownRemovesSocketAndClosesStore(t *testing.T) {
	r := start(t, true, 0)
	r.submit(t, "j4")
	r.waitState(t, "j4", "done")
	r.shutdown(t)
	if _, err := os.Stat(r.cfg.Socket); !os.IsNotExist(err) {
		t.Errorf("socket still there: %v", err)
	}
	st, err := job.Open(filepath.Join(r.cfg.StateDir, "jobs.db"))
	if err != nil {
		t.Fatalf("store not openable after shutdown: %v", err)
	}
	defer st.Close()
	if j, err := st.Get(context.Background(), "j4"); err != nil || j.State != job.Done {
		t.Errorf("job after shutdown = %+v, %v", j, err)
	}
	if fi, err := os.Stat(r.cfg.StateDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode: %v %v", fi, err)
	}
}

func TestRestartAdoptsStore(t *testing.T) {
	r := start(t, true, 0)
	r.submit(t, "j5")
	r.waitState(t, "j5", "done")
	r.shutdown(t)

	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, r.cfg, slog.New(slog.NewJSONHandler(logs, nil))) }()
	defer func() { cancel(); <-done }()
	c := api.NewClient(r.cfg.Socket)
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, err := c.Get(ctx, "j5"); err == nil {
			if v.State != "done" {
				t.Fatalf("state after restart = %s", v.State)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarted daemon does not serve the old job\n%s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTailLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	os.WriteFile(p, []byte("a\nb\nc\nd\n"), 0o600)
	f, _ := os.Open(p)
	defer f.Close()
	if got, _ := tailLines(f, 8, 2); got != "c\nd\n" {
		t.Errorf("tail 2 = %q", got)
	}
	if got, _ := tailLines(f, 8, 10); got != "a\nb\nc\nd\n" {
		t.Errorf("tail 10 = %q", got)
	}
	if got, _ := tailLines(f, 8, 4); got != "a\nb\nc\nd\n" {
		t.Errorf("tail 4 = %q", got)
	}
	if got, _ := tailLines(f, 4, 10); got != "a\nb\n" {
		t.Errorf("bytes appended after the stat must not be read: %q", got)
	}
	if got, _ := tailLines(f, 100, 1); got != "d\n" {
		t.Errorf("a file shorter than at the stat: %q", got)
	}
	os.WriteFile(p, []byte("\n\nz\n"), 0o600)
	if got, _ := tailLines(f, 4, 2); got != "\nz\n" {
		t.Errorf("empty lines = %q", got)
	}
}
