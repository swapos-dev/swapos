package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

func lastEnv(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestJobIDEnvAlwaysSetAndNotOverridable(t *testing.T) {
	for _, withUser := range []bool{false, true} {
		var f *rtFixture
		if withUser {
			f, _, _ = jobUserFixture(t)
		} else {
			f = newFixture(t)
		}
		f.spec.ExtraEnv = []string{"SWAPOS_JOB_ID=someone-else", "CLAUDE_CONFIG_DIR=/evil", "FOO=bar"}
		f.rt.cfg.BaseEnv = []string{"PATH=/bin", "SWAPOS_JOB_ID=base-leak"}
		if err := f.rt.Start(context.Background(), &job.Job{ID: "job-7"}); err != nil {
			t.Fatal(err)
		}
		sp, _ := f.starter.last()
		var ids int
		for _, kv := range sp.Env {
			if strings.HasPrefix(kv, "SWAPOS_JOB_ID=") {
				ids++
			}
		}
		if ids != 1 || lastEnv(sp.Env)[JobIDEnv] != "job-7" || JobIDEnv != "SWAPOS_JOB_ID" {
			t.Fatalf("user=%v: %d SWAPOS_JOB_ID entries, value %q", withUser, ids, lastEnv(sp.Env)[JobIDEnv])
		}
		if lastEnv(sp.Env)["CLAUDE_CONFIG_DIR"] == "/evil" || lastEnv(sp.Env)["FOO"] != "bar" {
			t.Fatalf("env = %v", sp.Env)
		}
	}
}

func TestJobUserWithoutBaseEnvFailsClosed(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.BaseEnv = nil // would fall back to the daemon's own environment
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if err == nil || !errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("err = %v, want a permanent refusal", err)
	}
	if len(f.starter.specs) != 0 {
		t.Fatal("no process may start with the daemon's environment")
	}
	// Without a job user nil still means os.Environ(), as before.
	g := newFixture(t)
	g.rt.cfg.BaseEnv = nil
	if err := g.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
}

func TestPermanentRefusalsWrapErrPermanent(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.Cgroups = f.cgs // no cgroup fd
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); !errors.Is(err, supervisor.ErrPermanent) || !errors.Is(err, ErrNoCgroupFD) {
		t.Fatalf("no cgroup fd: %v", err)
	}
	f, _, _ = jobUserFixture(t)
	f.rt.cfg.ExecHelper = ""
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); !errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("no helper: %v", err)
	}
	f, _, _ = jobUserFixture(t)
	f.rt.cfg.CheckWorkdir = func(string) error { return errors.New("workdir must be owned by the job user") }
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, supervisor.ErrPermanent) || !strings.Contains(err.Error(), "workdir must be owned by the job user") {
		t.Fatalf("workdir: %v", err)
	}
	if len(f.starter.specs) != 0 {
		t.Fatal("nothing may start for a refused workdir")
	}
	// A transient error is not permanent.
	g := newFixture(t)
	g.rt.cfg.Accounts = StaticAccount{}
	if err := g.rt.Start(context.Background(), &job.Job{ID: "job1"}); errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("no account must stay retryable: %v", err)
	}
}

func TestExecStarterNoFallbackErrorIsPermanent(t *testing.T) {
	_, err := ExecStarter{}.Start(ProcSpec{Args: []string{"/bin/true"}, ExecHelper: "/bin/true", Credential: &syscall.Credential{Uid: 1, Gid: 1}})
	if !errors.Is(err, supervisor.ErrPermanent) {
		t.Fatalf("err = %v", err)
	}
}

// --- handoff location and safe reads -----------------------------------------

func writeHandoff(t *testing.T, state, jobID, session, text string) string {
	t.Helper()
	dir := filepath.Join(state, jobID, "handoff")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, session+".md")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const sess = "11111111-2222-4333-8444-555555555555"

func TestHandoffReadFromPerJobStateDir(t *testing.T) {
	f, _, state := jobUserFixture(t)
	writeHandoff(t, state, "job1", sess, "  the plan  \n")
	// A decoy in the old shared location must be ignored with job dirs.
	f.rt.cfg.HandoffFile = func(string) (string, error) { return "/nonexistent/should-not-be-used", nil }
	if got := f.rt.agentHandoff("job1", sess); got != "the plan" {
		t.Fatalf("handoff = %q", got)
	}
	if got := f.rt.agentHandoff("job2", sess); got != "" {
		t.Fatalf("another job's handoff must not be read, got %q", got)
	}
	if got := f.rt.agentHandoff("../job1", sess); got != "" {
		t.Fatalf("bad job id: %q", got)
	}
}

func TestHandoffRefusesSymlinksFifosAndEscapes(t *testing.T) {
	f, _, state := jobUserFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	// final element is a symlink
	p := writeHandoff(t, state, "job1", sess, "x")
	_ = os.Remove(p)
	if err := os.Symlink(secret, p); err != nil {
		t.Fatal(err)
	}
	if got := f.rt.agentHandoff("job1", sess); got != "" {
		t.Fatalf("symlinked handoff read: %q", got)
	}
	// the handoff directory is a symlink leaving the state root
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, sess+".md"), []byte("TOP SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(state, "job1", "handoff")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(state, "job1", "handoff")); err != nil {
		t.Fatal(err)
	}
	if got := f.rt.agentHandoff("job1", sess); got != "" {
		t.Fatalf("handoff dir symlink escaped the state root: %q", got)
	}
	// a FIFO must not block the daemon
	if err := os.Remove(filepath.Join(state, "job1", "handoff")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "job1", "handoff"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(state, "job1", "handoff", sess+".md"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- f.rt.agentHandoff("job1", sess) }()
	select {
	case got := <-done:
		if got != "" {
			t.Fatalf("fifo read: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reading a FIFO handoff blocked")
	}
}

func TestHandoffSizeCap(t *testing.T) {
	f, _, state := jobUserFixture(t)
	writeHandoff(t, state, "job1", sess, strings.Repeat("a", 3*maxHandoffFile))
	got := f.rt.agentHandoff("job1", sess)
	if len(got) > maxHandoffFile+64 || !strings.Contains(got, "truncated") {
		t.Fatalf("len %d, want a capped, marked read", len(got))
	}
}

func TestHandoffWithoutJobDirsUsesConfiguredPathSafely(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	good := filepath.Join(dir, "good.md")
	if err := os.WriteFile(good, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	path := good
	f.rt.cfg.HandoffFile = func(string) (string, error) { return path, nil }
	if got := f.rt.agentHandoff("job1", sess); got != "hello" {
		t.Fatalf("unchanged path = %q", got)
	}
	path = link
	if got := f.rt.agentHandoff("job1", sess); got != "" {
		t.Fatalf("symlinked handoff read: %q", got)
	}
}

func TestOpenHandoffForTheProbe(t *testing.T) {
	f, _, state := jobUserFixture(t)
	// Not running: no job is known for the session.
	if _, _, err := f.rt.OpenHandoff(sess); err == nil {
		t.Fatal("unknown session must have no handoff")
	}
	f.rt.sessions[sess] = "job1"
	if _, _, err := f.rt.OpenHandoff(sess); err == nil {
		t.Fatal("no file yet")
	}
	want := writeHandoff(t, state, "job1", sess, "")
	if file, fi, err := f.rt.OpenHandoff(sess); err != nil || fi.Size() != 0 {
		t.Fatalf("an empty file opens with size 0: %v %v", fi, err)
	} else {
		file.Close()
	}
	if err := os.WriteFile(want, []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, fi, err := f.rt.OpenHandoff(sess)
	if err != nil || fi.Size() != 5 {
		t.Fatalf("ready handoff: %v %v", fi, err)
	}
	file.Close()
	_ = os.Remove(want)
	if err := os.Symlink("/etc/passwd", want); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.rt.OpenHandoff(sess); err == nil {
		t.Fatal("a symlink must not count as a ready handoff")
	}
	// The job swaps its handoff directory for a symlink out of the state root: the
	// open is done below the root, so it fails instead of reading elsewhere.
	if err := os.RemoveAll(filepath.Join(state, "job1", "handoff")); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, sess+".md"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(state, "job1", "handoff")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.rt.OpenHandoff(sess); err == nil {
		t.Fatal("a symlinked handoff directory must not lead out of the state root")
	}
	// Without job dirs the configured location is used, final symlink refused.
	g := newFixture(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "h.md")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.rt.cfg.HandoffFile = func(string) (string, error) { return real, nil }
	file, _, err = g.rt.OpenHandoff("s1")
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	link := filepath.Join(dir, "l.md")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	g.rt.cfg.HandoffFile = func(string) (string, error) { return link, nil }
	if _, _, err := g.rt.OpenHandoff("s1"); err == nil {
		t.Fatal("symlinked handoff must be refused")
	}
}

func TestJobUserWithoutAgentBinaryIsRefused(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.Binary = "" // claude_binary was not found when the daemon started
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, supervisor.ErrPermanent) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v, want a permanent refusal", err)
	}
	if len(f.starter.specs) != 0 {
		t.Fatal("no process may start without a checked agent binary")
	}
}
