package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// fakeAttached stands in for a pidfd.
type fakeAttached struct {
	pid     int
	done    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	sigs    []os.Signal
	closed  bool
	exitOn  os.Signal // exits when signalled with it
	waitErr error
}

func newAttached(pid int) *fakeAttached {
	return &fakeAttached{pid: pid, done: make(chan struct{}), waitErr: ErrExitUnknown}
}

func (p *fakeAttached) PID() int       { return p.pid }
func (p *fakeAttached) InCgroup() bool { return true }
func (p *fakeAttached) Wait() error    { <-p.done; return p.waitErr }
func (p *fakeAttached) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}
func (p *fakeAttached) finish() { p.once.Do(func() { close(p.done) }) }
func (p *fakeAttached) Signal(s os.Signal) error {
	p.mu.Lock()
	p.sigs = append(p.sigs, s)
	p.mu.Unlock()
	if p.exitOn != nil && s == p.exitOn {
		p.finish()
	}
	return nil
}
func (p *fakeAttached) Close() error { p.mu.Lock(); p.closed = true; p.mu.Unlock(); return nil }
func (p *fakeAttached) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

type fakeAttacher struct {
	mu    sync.Mutex
	procs map[int]*fakeAttached
}

func (a *fakeAttacher) Attach(pid int) (AttachedProc, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.procs[pid]; ok {
		return p, nil
	}
	return nil, errors.New("no such process")
}

type adoptFixture struct {
	*rtFixture
	lr  *leaseRec
	att *fakeAttacher
	bin string
	job *job.Job
	// environ is the CLAUDE_CONFIG_DIR of the fake processes: "" = the account's
	// run copy, "skip" = no environ file.
	environ string
}

const adoptSession = "11111111-2222-4333-8444-555555555555"

func newAdoptFixture(t *testing.T) *adoptFixture {
	t.Helper()
	f, lr := leaseFixture(t)
	a := &adoptFixture{rtFixture: f, lr: lr, att: &fakeAttacher{procs: map[int]*fakeAttached{}}}
	a.bin = filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(a.bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.rt.cfg.Binary = a.bin
	f.rt.cfg.ProcRoot = t.TempDir()
	f.rt.cfg.Attacher = a.att
	a.job = &job.Job{ID: "job1", Session: adoptSession, Account: "acct-a"}
	return a
}

// proc adds a fake process to the job's cgroup and /proc tree.
func (a *adoptFixture) proc(t *testing.T, pid int, exe string, args ...string) *fakeAttached {
	t.Helper()
	dir := filepath.Join(a.rt.cfg.ProcRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(args, "\x00") + "\x00"
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmd), 0o644); err != nil {
		t.Fatal(err)
	}
	if a.environ != "skip" {
		env := a.environ
		if env == "" {
			env = a.cfgDir
		}
		if err := os.WriteFile(filepath.Join(dir, "environ"), []byte("PATH=/bin\x00CLAUDE_CONFIG_DIR="+env+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cg, err := a.lr.pf.Create(a.job.ID, a.spec.Limits)
	if err != nil {
		t.Fatal(err)
	}
	g := cg.(*popCgroup)
	g.pids = append(g.pids, pid)
	g.pop.Store(true)
	p := newAttached(pid)
	a.att.procs[pid] = p
	return p
}

func (a *adoptFixture) agentArgs(session string) []string {
	return []string{"claude", "-p", "--resume", session, "--output-format", "stream-json", "--", "go"}
}

func TestAdoptRunningAgent(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	a.proc(t, 501, "/bin/sleep", "sleep", "100") // an orphaned tool
	ok, err := a.rt.Adopt(context.Background(), a.job)
	if !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	if !a.rt.Alive(a.job) {
		t.Fatal("adopted agent must be alive")
	}
	if n, rel := a.lr.state(); n != 1 || rel[0] != 0 {
		t.Fatalf("lease: acquired %d releases %v", n, rel)
	}
	if a.lr.accounts[0] != "acct-a" {
		t.Fatalf("lease taken for %v", a.lr.accounts)
	}
	if err := a.rt.Start(context.Background(), a.job); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second process on the session must be refused, got %v", err)
	}
	if p.isClosed() {
		t.Fatal("the adopted handle must stay open")
	}
	if got := a.rec.get(); hasEv(got, "kill") {
		t.Fatalf("adopt must not kill: %v", got)
	}
}

func hasEv(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestAdoptExitHandledAndLeaseReleasedOnce(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	a.lr.pf.populate("job1", false) // the tree is gone with the agent
	p.finish()
	waitFor(t, func() bool { exited, _ := a.rt.Exit(a.job); return exited })
	if exited, err := a.rt.Exit(a.job); !exited || !errors.Is(err, ErrExitUnknown) {
		t.Fatalf("exit = %v, %v: status of a non-child is unknown", exited, err)
	}
	if a.rt.Alive(a.job) {
		t.Fatal("alive after exit")
	}
	a.rt.Reap()
	a.rt.Reap()
	a.lr.waitReleased(t, 1)
	// The session is free again: a resume is not refused as busy.
	if err := a.rt.Start(context.Background(), a.job); err != nil {
		t.Fatalf("start after the adopted agent exited: %v", err)
	}
	if _, rel := a.lr.state(); !allOnce(rel[:1]) {
		t.Fatalf("first lease released %v", rel)
	}
}

func TestAdoptedSuccessResultCountsAsStatusZero(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	logDir := filepath.Join(a.logs, "job1")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "stdout.jsonl")
	if err := os.WriteFile(logPath, []byte(`{"type":"assistant"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	// The agent writes its result after the adoption, then exits.
	lf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = lf.WriteString(`{"type":"result","subtype":"success","is_error":false}` + "\n")
	_ = lf.Close()
	p.finish()
	waitFor(t, func() bool { exited, _ := a.rt.Exit(a.job); return exited })
	if _, err := a.rt.Exit(a.job); err != nil {
		t.Fatalf("a success result as last line means status 0, got %v", err)
	}
	// An error result, or a result that is not the last line, stays unknown.
	for _, bad := range []string{
		`{"type":"result","subtype":"success","is_error":true}` + "\n",
		`{"type":"result","subtype":"success","is_error":false}` + "\n" + `{"type":"assistant"}` + "\n",
		`{"type":"result","subtype":"success","is_error":false}`, // unfinished line
		"",
	} {
		if err := os.WriteFile(filepath.Join(logDir, "stdout.jsonl"), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.rt.adoptedExit("job1", 0); !errors.Is(err, ErrExitUnknown) {
			t.Errorf("log %q: %v, want unknown", bad, err)
		}
	}
}

func TestAdoptNoLiveProcess(t *testing.T) {
	a := newAdoptFixture(t)
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || err != nil {
		t.Fatalf("empty cgroup: %v, %v", ok, err)
	}
	if n, _ := a.lr.state(); n != 0 {
		t.Fatalf("no lease for nothing, got %d", n)
	}
	// Only a tool of the job is left: not the agent.
	a.proc(t, 501, "/bin/sleep", "sleep", "100")
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || !errors.Is(err, ErrNoAgent) {
		t.Fatalf("tool only: %v, %v", ok, err)
	}
	// An agent of another session is not this job's.
	a.proc(t, 502, a.bin, a.agentArgs("99999999-2222-4333-8444-555555555555")...)
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || !errors.Is(err, ErrNoAgent) {
		t.Fatalf("other session: %v, %v", ok, err)
	}
	// A job without a session has nothing to match.
	if ok, err := a.rt.Adopt(context.Background(), &job.Job{ID: "job1", Account: "acct-a"}); ok || err != nil {
		t.Fatalf("no session: %v, %v", ok, err)
	}
	// The prompt after "--" never counts as a flag.
	a.proc(t, 503, a.bin, "claude", "-p", "--", "--resume", adoptSession)
	if ok, _ := a.rt.Adopt(context.Background(), a.job); ok {
		t.Fatal("an argument after -- must not match")
	}
}

func TestAdoptAmbiguousCandidates(t *testing.T) {
	a := newAdoptFixture(t)
	p1 := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	p2 := a.proc(t, 600, a.bin, a.agentArgs(adoptSession)...)
	ok, err := a.rt.Adopt(context.Background(), a.job)
	if ok || !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	assertLeaseHeld(t, a.lr)
	if !p1.isClosed() || !p2.isClosed() {
		t.Fatal("handles of a failed adopt must be closed")
	}
	// The session is not left reserved: a restart can proceed.
	if err := a.rt.Start(context.Background(), a.job); err != nil {
		t.Fatalf("start after a failed adopt: %v", err)
	}
}

func TestAdoptSkipsExitedProcess(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	p.finish() // a zombie still listed in cgroup.procs
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || !errors.Is(err, ErrNoAgent) {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	if !p.isClosed() {
		t.Fatal("handle of an exited process must be closed")
	}
}

func TestAdoptInterpreterStart(t *testing.T) {
	a := newAdoptFixture(t)
	node := filepath.Join(t.TempDir(), "node")
	if err := os.WriteFile(node, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "claude-link") // how PATH reaches the script
	if err := os.Symlink(a.bin, link); err != nil {
		t.Fatal(err)
	}
	a.proc(t, 500, node, "node", link, "-p", "--session-id", adoptSession, "--", "go")
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
}

func TestAdoptRejectsForeignUser(t *testing.T) {
	a := newAdoptFixture(t)
	a.rt.cfg.JobUser = &JobUser{Name: "job", UID: uint32(os.Getuid()) + 1}
	a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	if ok, err := a.rt.Adopt(context.Background(), a.job); ok || !errors.Is(err, ErrNoAgent) {
		t.Fatalf("a process of another uid must not be adopted: %v, %v", ok, err)
	}
	a.rt.cfg.JobUser = &JobUser{Name: "job", UID: uint32(os.Getuid())}
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("own uid: %v, %v", ok, err)
	}
}

func TestAdoptedStopKillsTree(t *testing.T) {
	a := newAdoptFixture(t)
	p := a.proc(t, 500, a.bin, a.agentArgs(adoptSession)...)
	p.exitOn = syscall.SIGTERM
	if ok, err := a.rt.Adopt(context.Background(), a.job); !ok || err != nil {
		t.Fatalf("adopt = %v, %v", ok, err)
	}
	a.lr.pf.populate("job1", false) // the kill empties the cgroup (fake)
	if err := a.rt.Stop(context.Background(), a.job); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	sigs := len(p.sigs)
	p.mu.Unlock()
	if sigs != 1 || !hasEv(a.rec.get(), "kill") {
		t.Fatalf("signals %d, events %v", sigs, a.rec.get())
	}
	a.lr.waitReleased(t, 1)
}

func TestAdoptWithoutCgroupsDoesNothing(t *testing.T) {
	f := newFixture(t)
	f.rt.cfg.Cgroups = NoopCgroups{}
	if ok, err := f.rt.Adopt(context.Background(), &job.Job{ID: "job1", Session: adoptSession, Account: "acct-a"}); ok || err != nil {
		t.Fatalf("no cgroups: %v, %v", ok, err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}
