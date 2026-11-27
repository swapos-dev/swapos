package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// recorder logs ordered events from the fake cgroup and starter.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.events = append(r.events, s)
	r.mu.Unlock()
}

func (r *recorder) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

type fakeCgroup struct {
	rec       *recorder
	populated bool
	pids      []int // cgroup.procs
	pidsMu    sync.Mutex
}

func (c *fakeCgroup) OpenDir() (*os.File, error)      { return nil, nil }
func (c *fakeCgroup) AddProc(pid int) error           { c.rec.add("addproc"); return nil }
func (c *fakeCgroup) Kill() error                     { c.rec.add("kill"); return nil }
func (c *fakeCgroup) WaitEmpty(context.Context) error { c.rec.add("waitempty"); return nil }
func (c *fakeCgroup) Populated() (bool, error)        { return c.populated, nil }
func (c *fakeCgroup) Procs() ([]int, error) {
	c.pidsMu.Lock()
	defer c.pidsMu.Unlock()
	return append([]int(nil), c.pids...), nil
}
func (c *fakeCgroup) Stats() (uint64, uint64, error) { return 42, 7, nil }
func (c *fakeCgroup) Remove() error                  { c.rec.add("remove"); return nil }

type fakeFactory struct {
	rec    *recorder
	groups map[string]*fakeCgroup
	limits map[string]cgroup.Limits
}

func (f *fakeFactory) Lookup(name string) (Cgroup, bool, error) {
	g, ok := f.groups[name]
	if !ok {
		return nil, false, nil
	}
	return g, true, nil
}

func (f *fakeFactory) Create(name string, lim cgroup.Limits) (Cgroup, error) {
	f.rec.add("create:" + name)
	f.limits[name] = lim
	if g, ok := f.groups[name]; ok {
		return g, nil
	}
	g := &fakeCgroup{rec: f.rec}
	f.groups[name] = g
	return g, nil
}

type fakeProc struct {
	pid      int
	done     chan struct{}
	signals  []os.Signal
	mu       sync.Mutex
	exitOnTE bool // exit when signalled with SIGTERM
}

func (p *fakeProc) PID() int       { return p.pid }
func (p *fakeProc) InCgroup() bool { return true }
func (p *fakeProc) Wait() error    { <-p.done; return nil }
func (p *fakeProc) Signal(s os.Signal) error {
	p.mu.Lock()
	p.signals = append(p.signals, s)
	p.mu.Unlock()
	// SIGKILL cannot be ignored: a fake that survived it would leave a Wait on
	// it blocked for ever.
	if p.exitOnTE || s == sigkill {
		p.finish()
	}
	return nil
}
func (p *fakeProc) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
	default:
		close(p.done)
	}
}

// fakePID is the pid of the first fake process: above the kernel's largest pid
// (2^22), so /proc never describes some real process in its place.
const fakePID = 1 << 30

type fakeStarter struct {
	rec     *recorder
	mu      sync.Mutex
	specs   []ProcSpec
	procs   []*fakeProc
	termEnd bool
}

func (s *fakeStarter) Start(sp ProcSpec) (Process, error) {
	s.rec.add("start")
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &fakeProc{pid: fakePID + len(s.procs), done: make(chan struct{}), exitOnTE: s.termEnd}
	s.specs = append(s.specs, sp)
	s.procs = append(s.procs, p)
	return p, nil
}

func (s *fakeStarter) last() (ProcSpec, *fakeProc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.specs[len(s.specs)-1], s.procs[len(s.procs)-1]
}

type rtFixture struct {
	rt      *Runtime
	rec     *recorder
	starter *fakeStarter
	cgs     *fakeFactory
	store   string
	cfgDir  string
	logs    string
	spec    RunSpec
	interr  []string
}

func newFixture(t *testing.T) *rtFixture {
	t.Helper()
	f := &rtFixture{rec: &recorder{}, store: t.TempDir(), cfgDir: t.TempDir(), logs: t.TempDir()}
	f.starter = &fakeStarter{rec: f.rec}
	f.cgs = &fakeFactory{rec: f.rec, groups: map[string]*fakeCgroup{}, limits: map[string]cgroup.Limits{}}
	f.spec = RunSpec{
		Dir: "/srv/proj.x/app", Prompt: "do the thing", Model: "sonnet",
		AllowedTools: []string{"Bash", "Read"}, Effort: "high",
		ExtraEnv: []string{"FOO=bar"}, Limits: cgroup.Limits{PidsMax: 100},
	}
	f.rt = NewRuntime(RuntimeConfig{
		Specs:       func(string) (RunSpec, error) { return f.spec, nil },
		Accounts:    StaticAccount{Name: "acct-a", Dir: f.cfgDir},
		Cgroups:     f.cgs,
		Store:       f.store,
		Logs:        f.logs,
		Starter:     f.starter,
		BaseEnv:     []string{"PATH=/bin", "CLAUDE_CONFIG_DIR=/wrong"},
		Interrupted: func(string) []string { return f.interr },
		StopGrace:   50 * time.Millisecond,
		KillTimeout: time.Second,
	})
	return f
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/work/demo-runtime": "-srv-work-demo-runtime",
		"/srv/proj.x/app":        "-srv-proj-x-app",
		"/home/u/.config/a.b":    "-home-u--config-a-b",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUUIDv4(t *testing.T) {
	a, _ := newUUID()
	b, _ := newUUID()
	if !uuidRe.MatchString(a) || a == b {
		t.Fatalf("bad uuids %q %q", a, b)
	}
}

func TestStartNewSession(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	sp, p := f.starter.last()
	if !uuidRe.MatchString(j.Session) || j.Account != "acct-a" {
		t.Fatalf("job session/account = %q/%q", j.Session, j.Account)
	}
	want := []string{"claude", "-p", "--session-id", j.Session, "--model", "sonnet",
		"--output-format", "stream-json", "--verbose", "--allowedTools", "Bash,Read", "--effort", "high", "--", "do the thing"}
	if !reflect.DeepEqual(sp.Args, want) {
		t.Errorf("argv = %q\nwant   %q", sp.Args, want)
	}
	if sp.Dir != f.spec.Dir {
		t.Errorf("cwd = %q", sp.Dir)
	}
	cfgVals := 0
	for _, kv := range sp.Env {
		if strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			cfgVals++
			if kv != "CLAUDE_CONFIG_DIR="+f.cfgDir {
				t.Errorf("env = %q", kv)
			}
		}
	}
	if cfgVals != 1 {
		t.Errorf("CLAUDE_CONFIG_DIR appears %d times", cfgVals)
	}
	if !contains(sp.Env, "FOO=bar") || !contains(sp.Env, "PATH=/bin") {
		t.Errorf("env missing entries: %q", sp.Env)
	}
	if f.cgs.limits["job1"].PidsMax != 100 {
		t.Errorf("limits not applied: %+v", f.cgs.limits["job1"])
	}
	// Symlinks into the store.
	assertLink(t, filepath.Join(f.cfgDir, "projects", "-srv-proj-x-app"), filepath.Join(f.store, "-srv-proj-x-app"))
	assertLink(t, filepath.Join(f.cfgDir, "file-history", j.Session), filepath.Join(f.store, "file-history", j.Session))
	if !f.rt.Alive(j) {
		t.Error("not alive while running")
	}
	cpu, io, err := f.rt.Stats(j)
	if err != nil || cpu != 42 || io != 7 {
		t.Errorf("stats = %d %d %v", cpu, io, err)
	}
	p.finish()
	waitExit(t, f.rt, j)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func assertLink(t *testing.T, link, target string) {
	t.Helper()
	got, err := os.Readlink(link)
	if err != nil || got != target {
		t.Errorf("readlink %s = %q, %v; want %q", link, got, err, target)
	}
}

func waitExit(t *testing.T, rt *Runtime, j *job.Job) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ex, _ := rt.Exit(j); ex {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("process did not exit")
}

func TestResumeUsesResumeFlag(t *testing.T) {
	f := newFixture(t)
	f.interr = []string{"agent-7 (research)"}
	j := &job.Job{ID: "job2", Session: "11111111-2222-4333-8444-555555555555"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	sp, p := f.starter.last()
	last := sp.Args[len(sp.Args)-1]
	if sp.Args[1] != "-p" || sp.Args[2] != "--resume" || sp.Args[len(sp.Args)-2] != "--" || !strings.HasPrefix(last, ResumePrompt) || !strings.Contains(last, "agent-7 (research)") {
		t.Errorf("resume prompt wrong: %q", last)
	}
	if sp.Args[3] != j.Session || contains(sp.Args, "--session-id") {
		t.Errorf("argv = %q", sp.Args)
	}
	if j.Session != "11111111-2222-4333-8444-555555555555" {
		t.Error("session changed on resume")
	}
	p.finish()
	waitExit(t, f.rt, j)
}

func TestRefuseRealDirectory(t *testing.T) {
	f := newFixture(t)
	real := filepath.Join(f.cfgDir, "projects", "-srv-proj-x-app")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(real, "transcript.jsonl")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	j := &job.Job{ID: "job3"}
	err := f.rt.Start(context.Background(), j)
	if !errors.Is(err, ErrNotSymlink) {
		t.Fatalf("err = %v, want ErrNotSymlink", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("user data touched: %v", err)
	}
	if len(f.starter.specs) != 0 || j.Session != "" {
		t.Error("process started or job mutated despite refusal")
	}
	// A failed start must not leave the session locked.
	if err := os.RemoveAll(real); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatalf("retry after refusal: %v", err)
	}
}

func TestWrongSymlinkIsReplaced(t *testing.T) {
	f := newFixture(t)
	link := filepath.Join(f.cfgDir, "projects", "-srv-proj-x-app")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent", link); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job4"}); err != nil {
		t.Fatal(err)
	}
	assertLink(t, link, filepath.Join(f.store, "-srv-proj-x-app"))
}

// finishOnKill ends p once the fake cgroup is killed, as cgroup.kill would.
func finishOnKill(f *rtFixture, p *fakeProc) {
	seen := len(f.rec.get())
	go func() {
		for !contains(f.rec.get()[seen:], "kill") {
			time.Sleep(2 * time.Millisecond)
		}
		p.finish()
	}()
}

func TestNudgeStopsTheRunningAgentThenResumes(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job5"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	sess := j.Session
	_, p := f.starter.last()
	finishOnKill(f, p)
	if err := f.rt.Nudge(context.Background(), j); err != nil {
		t.Fatalf("Nudge while running: %v", err)
	}
	var tail []string
	for _, e := range f.rec.get() {
		if e == "kill" || e == "waitempty" || e == "start" {
			tail = append(tail, e)
		}
	}
	if want := []string{"start", "kill", "waitempty", "start"}; !reflect.DeepEqual(tail, want) {
		t.Fatalf("event order = %v, want %v", tail, want)
	}
	sp, p2 := f.starter.last()
	if sp.Args[len(sp.Args)-1] != NudgePrompt || sp.Args[2] != "--resume" || sp.Args[3] != sess || j.Session != sess {
		t.Errorf("nudge argv = %q", sp.Args)
	}
	if !f.rt.Alive(j) {
		t.Error("the resumed agent must be tracked")
	}
	p2.finish()
	waitExit(t, f.rt, j)
}

func TestNudgeNeverStartsBesideAProcessThatSurvivesTheKill(t *testing.T) {
	f := newFixture(t)
	f.rt.cfg.KillTimeout = 50 * time.Millisecond
	j := &job.Job{ID: "job5"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last() // ignores the kill
	if err := f.rt.Nudge(context.Background(), j); err == nil {
		t.Fatal("Nudge must fail")
	}
	if len(f.starter.specs) != 1 {
		t.Fatal("second process started")
	}
	p.finish()
	waitExit(t, f.rt, j)
}

func TestNudgeDoesNothingAfterShutdown(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job5"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.rt.Nudge(ctx, j); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if contains(f.rec.get(), "kill") || len(f.starter.specs) != 1 || !f.rt.Alive(j) {
		t.Fatalf("the agent was touched: %v", f.rec.get())
	}
	_, p := f.starter.last()
	p.finish()
	waitExit(t, f.rt, j)
}

// A shutdown that arrives while the tree is being killed starts nothing.
func TestNudgeStartsNothingWhenShutdownArrivesDuringTheKill(t *testing.T) {
	f, lr := leaseFixture(t)
	j := &job.Job{ID: "job1"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	ctx, cancel := context.WithCancel(context.Background())
	lr.pf.groups["job1"].onKill = func() { p.finish(); cancel() }
	if err := f.rt.Nudge(ctx, j); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(f.starter.specs) != 1 {
		t.Fatal("started during shutdown")
	}
}

func TestNudgeLeavesASessionHeldElsewhereAlone(t *testing.T) {
	f := newFixture(t)
	sess := "11111111-2222-4333-8444-555555555555"
	other := NewRuntime(f.rt.cfg) // a second daemon on the same store
	theirs := &job.Job{ID: "job5", Session: sess}
	if err := other.Start(context.Background(), theirs); err != nil {
		t.Fatal(err)
	}
	err := f.rt.Nudge(context.Background(), &job.Job{ID: "job5", Session: sess})
	if !errors.Is(err, supervisor.ErrHeldElsewhere) {
		t.Fatalf("err = %v", err)
	}
	if contains(f.rec.get(), "kill") || len(f.starter.specs) != 1 {
		t.Fatalf("the other daemon's job was touched: %v", f.rec.get())
	}
	_, p := f.starter.last()
	p.finish()
	waitExit(t, other, theirs)
}

// Without cgroups the tree cannot be killed, but the agent itself must be, or a
// quiet job could never be nudged or restarted.
func TestNudgeWithoutCgroupsKillsTheAgent(t *testing.T) {
	f := newFixture(t)
	f.rt.cfg.Cgroups = NoopCgroups{}
	f.starter.termEnd = true // the fake ends on any signal
	j := &job.Job{ID: "job5"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	if err := f.rt.Nudge(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	signals := append([]os.Signal(nil), p.signals...)
	p.mu.Unlock()
	if !reflect.DeepEqual(signals, []os.Signal{sigkill}) || len(f.starter.specs) != 2 {
		t.Fatalf("signals %v, starts %d", signals, len(f.starter.specs))
	}
	_, p2 := f.starter.last()
	p2.finish()
	waitExit(t, f.rt, j)
}

func TestNudgeWithoutSession(t *testing.T) {
	f := newFixture(t)
	if err := f.rt.Nudge(context.Background(), &job.Job{ID: "j"}); !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v", err)
	}
}

func TestRestartOrder(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job6"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	sess := j.Session
	// The fake cgroup kill "ends" the process, as cgroup.kill would.
	f.cgs.groups["job6"].populated = true
	go func() {
		for {
			ev := f.rec.get()
			if contains(ev, "kill") {
				p.finish()
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if err := f.rt.Restart(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	var tail []string
	for _, e := range f.rec.get() {
		if e == "kill" || e == "waitempty" || e == "start" {
			tail = append(tail, e)
		}
	}
	if want := []string{"start", "kill", "waitempty", "start"}; !reflect.DeepEqual(tail, want) {
		t.Fatalf("event order = %v, want %v", tail, want)
	}
	sp, p2 := f.starter.last()
	if sp.Args[2] != "--resume" || sp.Args[3] != sess {
		t.Errorf("restart did not resume: %q", sp.Args)
	}
	p2.finish()
	waitExit(t, f.rt, j)
}

func TestRestartAfterDaemonRestartKillsOrphans(t *testing.T) {
	f := newFixture(t) // runtime has no record of the job
	j := &job.Job{ID: "job7", Session: "11111111-2222-4333-8444-555555555555"}
	if err := f.rt.Restart(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	ev := f.rec.get()
	if !reflect.DeepEqual(ev, []string{"create:job7", "kill", "waitempty", "start"}) {
		t.Fatalf("events = %v", ev)
	}
	_, p := f.starter.last()
	p.finish()
	waitExit(t, f.rt, j)
}

func TestStopTermThenKillThenRemove(t *testing.T) {
	f := newFixture(t) // process ignores SIGTERM
	j := &job.Job{ID: "job8"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	_, p := f.starter.last()
	go func() { // cgroup kill ends it
		for !contains(f.rec.get(), "kill") {
			time.Sleep(2 * time.Millisecond)
		}
		p.finish()
	}()
	if err := f.rt.Stop(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if len(p.signals) != 1 || p.signals[0] != sigterm {
		t.Errorf("signals = %v", p.signals)
	}
	ev := f.rec.get()
	n := len(ev)
	if ev[n-3] != "kill" || ev[n-2] != "waitempty" || ev[n-1] != "remove" {
		t.Errorf("events = %v", ev)
	}
	if f.rt.Alive(j) {
		t.Error("alive after stop")
	}
}

func TestStopGracefulExit(t *testing.T) {
	f := newFixture(t)
	f.starter.termEnd = true
	j := &job.Job{ID: "job9"}
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Stop(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}

func TestCanResume(t *testing.T) {
	f := newFixture(t)
	if !f.rt.CanResume(context.Background(), &job.Job{}) {
		t.Error("expected ok")
	}
	f.rt.cfg.Accounts = StaticAccount{}
	if f.rt.CanResume(context.Background(), &job.Job{}) {
		t.Error("expected not ok")
	}
	if err := f.rt.Start(context.Background(), &job.Job{ID: "x"}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("Start without account = %v", err)
	}
}

func TestSessionLockBetweenJobsAndProcesses(t *testing.T) {
	f := newFixture(t)
	sess := "11111111-2222-4333-8444-555555555555"
	a := &job.Job{ID: "a", Session: sess}
	b := &job.Job{ID: "b", Session: sess}
	if err := f.rt.Start(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Start(context.Background(), b); !errors.Is(err, ErrBusy) {
		t.Fatalf("second job on same session = %v, want ErrBusy", err)
	}
	// Another daemon (modelled by a second Runtime on the same store) hits the flock.
	other := NewRuntime(f.rt.cfg)
	if err := other.Start(context.Background(), &job.Job{ID: "c", Session: sess}); !errors.Is(err, ErrBusy) {
		t.Fatalf("other runtime = %v, want ErrBusy via flock", err)
	}
	_, p := f.starter.last()
	p.finish()
	waitExit(t, f.rt, a)
	if err := f.rt.Start(context.Background(), b); err != nil {
		t.Fatalf("after release: %v", err)
	}
	_, p2 := f.starter.last()
	p2.finish()
	waitExit(t, f.rt, b)
}

func TestRejectsUnsafeIDs(t *testing.T) {
	f := newFixture(t)
	for _, j := range []*job.Job{{ID: "../x"}, {ID: "a/b"}, {ID: "ok", Session: "../../etc"}} {
		if err := f.rt.Start(context.Background(), j); err == nil {
			t.Errorf("accepted %+v", j)
		}
	}
}

// Real os/exec path with a fake claude script and no cgroup.
func TestExecStarterWithFakeClaude(t *testing.T) {
	store, cfg, logs := t.TempDir(), t.TempDir(), t.TempDir()
	// Copy the script so the test does not depend on the checkout keeping the exec bit.
	src, err := os.ReadFile("testdata/runtime_fake_claude.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(script, src, 0o755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	rt := NewRuntime(RuntimeConfig{
		Binary:   script,
		Specs:    func(string) (RunSpec, error) { return RunSpec{Dir: work, Prompt: "hello", Model: "haiku"}, nil },
		Accounts: StaticAccount{Name: "a", Dir: cfg},
		Cgroups:  NoopCgroups{},
		Store:    store,
		Logs:     logs,
	})
	j := &job.Job{ID: "real1"}
	if err := rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	waitExit(t, rt, j)
	if ex, err := rt.Exit(j); !ex || err != nil {
		t.Fatalf("exit = %v %v", ex, err)
	}
	out, err := os.ReadFile(filepath.Join(logs, "real1", "stdout.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"config_dir":"`+cfg+`"`) || !strings.Contains(string(out), `"prompt":"hello"`) {
		t.Errorf("stdout = %s", out)
	}
	errOut, _ := os.ReadFile(filepath.Join(logs, "real1", "stderr.log"))
	if !strings.Contains(string(errOut), "fake-claude stderr") {
		t.Errorf("stderr = %s", errOut)
	}
	// Lock released: a nudge is possible again.
	if err := rt.Nudge(context.Background(), j); err != nil {
		t.Fatalf("nudge after exit: %v", err)
	}
	waitExit(t, rt, j)
}
