package claude

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// startStopped starts a process in dir and stops it, as a job sharing the uid
// can do to the __exec helper before it has changed directory.
func startStopped(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "30")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Process.Wait() })
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestWaitCwdProvesElsewhereOnlyPastTheHelper(t *testing.T) {
	want := openDirHandle(t, t.TempDir())
	other := t.TempDir()
	p := startStopped(t, other)
	const d = 100 * time.Millisecond
	for _, tc := range []struct {
		name, helper string
		want         cwdResult
	}{
		{"still the helper: nothing proven", "/bin/sleep", cwdUnknown},
		{"no helper: proven", "", cwdElsewhere},
		{"past the helper: proven", "/bin/sh", cwdElsewhere},
		{"helper cannot be inspected", "/no/such/helper", cwdUnknown},
	} {
		if got := waitCwd(p.Process.Pid, want.File, tc.helper, d); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	in := startStopped(t, want.Path)
	if got := waitCwd(in.Process.Pid, want.File, "/bin/sleep", d); got != cwdOK {
		t.Errorf("in the directory: %d", got)
	}
}

// A helper stopped before its chdir must not fail the job for good.
func TestRuntimeRetriesWhenTheHelperNeverChangesDirectory(t *testing.T) {
	old := cwdCheckWait
	cwdCheckWait = 150 * time.Millisecond
	defer func() { cwdCheckWait = old }()

	f, _, _ := jobUserFixture(t)
	good := openDirHandle(t, t.TempDir())
	f.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
		dup, err := os.Open(good.Path)
		return &VerifiedDir{File: dup, Path: good.Path}, err
	}
	f.rt.cfg.ExecHelper = "/bin/sleep" // the started process "is still the helper"
	ss := &sleepStarter{dir: t.TempDir()}
	f.rt.cfg.Starter = ss
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if err == nil || errors.Is(err, supervisor.ErrPermanent) || errors.Is(err, ErrWorkdirRefused) {
		t.Fatalf("Start = %v, want a retryable error", err)
	}
	if ss.cmd.ProcessState == nil {
		ss.cmd.Process.Kill()
		t.Error("the unconfirmed process was not killed and reaped")
	}
	if f.rt.Alive(&job.Job{ID: "job1"}) {
		t.Error("the runtime tracks the unconfirmed process")
	}
}

// The transcript is filed under the resolved directory the agent runs in, not
// under the name in the spec (a symlink, or a trailing slash).
func TestTranscriptUsesTheRecordedDirectory(t *testing.T) {
	real, _ := filepath.EvalSymlinks(t.TempDir())
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, given := range []string{link, real + "/", link + "/"} {
		f := newFixture(t)
		f.spec.Dir = given
		recorded := ""
		f.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
			recorded = real
			h, err := os.Open(real)
			return &VerifiedDir{File: h, Path: real}, err
		}
		f.rt.cfg.ResolvedDir = func(string) (string, error) {
			if recorded == "" {
				return "", job.ErrNotFound
			}
			return recorded, nil
		}
		j := &job.Job{ID: "job1"}
		if err := f.rt.Start(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		got, err := f.rt.Transcript(j)
		if want := filepath.Join(f.store, Slug(real), j.Session+".jsonl"); err != nil || got != want {
			t.Errorf("dir %q: transcript %q (%v), want %q", given, got, err, want)
		}
		_, p := f.starter.last()
		p.finish()
	}
}

func TestTranscriptWithoutARecord(t *testing.T) {
	f := newFixture(t)
	f.spec.Dir = "/srv/app/"
	j := &job.Job{ID: "job1", Session: "s1"}
	want := filepath.Join(f.store, Slug("/srv/app"), "s1.jsonl")
	// No resolver, and a resolver with no record yet: the cleaned spec dir.
	for _, resolve := range []func(string) (string, error){nil, func(string) (string, error) { return "", job.ErrNotFound }} {
		f.rt.cfg.ResolvedDir = resolve
		if got, err := f.rt.Transcript(j); err != nil || got != want {
			t.Errorf("%q (%v), want %q", got, err, want)
		}
	}
	// A broken store is an error, not a guess.
	f.rt.cfg.ResolvedDir = func(string) (string, error) { return "", fs.ErrPermission }
	if _, err := f.rt.Transcript(j); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("store error: %v", err)
	}
}
