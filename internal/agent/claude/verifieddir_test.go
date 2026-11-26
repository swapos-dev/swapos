package claude

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

func openDirHandle(t *testing.T, dir string) *VerifiedDir {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &VerifiedDir{File: f, Path: real}
}

// The agent starts in the directory that was verified, not in what ProcSpec.Dir
// names at exec time.
func TestExecStarterStartsFromTheVerifiedHandle(t *testing.T) {
	a, _ := filepath.EvalSymlinks(t.TempDir())
	b, _ := filepath.EvalSymlinks(t.TempDir())
	out := filepath.Join(t.TempDir(), "cwd")
	vd := openDirHandle(t, a)
	p, err := ExecStarter{}.Start(ProcSpec{
		Args: []string{"/bin/sh", "-c", "pwd -P > " + out}, Dir: b, DirFile: vd.File, // the name now leads to b
		Env: []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if strings.TrimSpace(string(got)) != a {
		t.Errorf("agent cwd = %q, want the verified %q (not %q)", got, a, b)
	}
}

type sleepStarter struct {
	dir string // where the process really starts
	cmd *exec.Cmd
}

type sleepProc struct{ cmd *exec.Cmd }

func (p sleepProc) PID() int                 { return p.cmd.Process.Pid }
func (p sleepProc) Wait() error              { return p.cmd.Wait() }
func (p sleepProc) Signal(s os.Signal) error { return p.cmd.Process.Signal(s) }
func (p sleepProc) InCgroup() bool           { return true }

func (s *sleepStarter) Start(ProcSpec) (Process, error) {
	s.cmd = exec.Command("/bin/sleep", "30")
	s.cmd.Dir = s.dir
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	return sleepProc{s.cmd}, nil
}

func TestRuntimeKillsAnAgentThatStartedElsewhere(t *testing.T) {
	old := cwdCheckWait
	cwdCheckWait = 150 * time.Millisecond
	defer func() { cwdCheckWait = old }()

	f := newFixture(t)
	good, _ := filepath.EvalSymlinks(t.TempDir())
	vd := openDirHandle(t, good)
	f.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
		dup, err := os.Open(vd.Path) // the runtime closes what the hook returns
		return &VerifiedDir{File: dup, Path: vd.Path}, err
	}
	other, _ := filepath.EvalSymlinks(t.TempDir())
	ss := &sleepStarter{dir: other}
	f.rt.cfg.Starter = ss
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, ErrWorkdirRefused) || !errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("Start = %v, want a permanent ErrWorkdirRefused", err)
	}
	done := make(chan struct{})
	go func() { ss.cmd.Process.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		ss.cmd.Process.Kill()
		t.Fatal("the misplaced process was left running")
	}
	if f.rt.Alive(&job.Job{ID: "job1"}) {
		t.Error("the runtime tracks a process that was refused")
	}
}

func TestRuntimeAcceptsAnAgentInTheVerifiedDir(t *testing.T) {
	f := newFixture(t)
	good, _ := filepath.EvalSymlinks(t.TempDir())
	vd := openDirHandle(t, good)
	f.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
		dup, err := os.Open(vd.Path)
		return &VerifiedDir{File: dup, Path: vd.Path}, err
	}
	ss := &sleepStarter{dir: good}
	f.rt.cfg.Starter = ss
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	ss.cmd.Process.Kill()
	ss.cmd.Process.Wait()
}

// ProcSpec carries the verified handle and the resolved path, not the name.
func TestRuntimePassesTheVerifiedDirToTheStarter(t *testing.T) {
	f := newFixture(t)
	real, _ := filepath.EvalSymlinks(t.TempDir())
	var closed *os.File
	f.rt.cfg.OnWorkdir = func(_, dir string) (*VerifiedDir, error) {
		if dir != f.spec.Dir {
			t.Errorf("hook got %q", dir)
		}
		h, err := os.Open(real)
		closed = h
		return &VerifiedDir{File: h, Path: real}, err
	}
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	sp, _ := f.starter.last()
	if sp.Dir != real || sp.DirFile == nil {
		t.Errorf("ProcSpec dir %q handle %v, want %q and a handle", sp.Dir, sp.DirFile, real)
	}
	if _, err := closed.Stat(); err == nil {
		t.Error("the handle must be closed once the start is over")
	}
	// A refusal from the hook fails the job for good, before anything starts.
	g := newFixture(t)
	g.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
		return nil, errors.Join(ErrWorkdirRefused, errors.New("no"))
	}
	if err := g.rt.Start(context.Background(), &job.Job{ID: "job1"}); !errors.Is(err, supervisor.ErrPermanent) || len(g.starter.specs) != 0 {
		t.Errorf("refused hook: %v, %d starts", err, len(g.starter.specs))
	}
	// Any other hook error is retried.
	h := newFixture(t)
	h.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) { return nil, errors.New("database is locked") }
	if err := h.rt.Start(context.Background(), &job.Job{ID: "job1"}); err == nil || errors.Is(err, supervisor.ErrPermanent) {
		t.Errorf("transient hook error: %v", err)
	}
}
