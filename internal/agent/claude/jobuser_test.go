package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/swapos-dev/swapos/internal/cgroup"
	"github.com/swapos-dev/swapos/internal/job"
)

// fdCgroup is a fake cgroup that, unlike fakeCgroup, hands out a directory fd.
type fdCgroup struct {
	*fakeCgroup
	dir string
}

func (c *fdCgroup) OpenDir() (*os.File, error) { return os.Open(c.dir) }

type fdFactory struct{ dir string }

func (f fdFactory) Create(string, cgroup.Limits) (Cgroup, error) {
	return &fdCgroup{fakeCgroup: &fakeCgroup{rec: &recorder{}}, dir: f.dir}, nil
}

func (fdFactory) Lookup(string) (Cgroup, bool, error) { return nil, false, nil }

// notInCgroupProc is a process that was started but did not land in the cgroup.
type notInCgroupProc struct{ fakeProc }

func (*notInCgroupProc) InCgroup() bool { return false }

type oneProcStarter struct {
	p    Process
	spec ProcSpec
}

func (s *oneProcStarter) Start(sp ProcSpec) (Process, error) { s.spec = sp; return s.p, nil }

func jobUserFixture(t *testing.T) (*rtFixture, string, string) {
	t.Helper()
	f := newFixture(t)
	roots := t.TempDir()
	home, state := filepath.Join(roots, "home"), filepath.Join(roots, "state")
	for _, d := range []string{home, state} {
		if err := os.Mkdir(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	f.rt.cfg.Cgroups = fdFactory{dir: t.TempDir()}
	f.rt.cfg.JobUser = &JobUser{Name: "swapos-job", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	f.rt.cfg.ExecHelper = "/usr/local/bin/swapos"
	f.rt.cfg.Binary = "/usr/local/bin/claude"
	f.rt.cfg.JobDirs = &JobDirs{HomeRoot: home, StateRoot: state, UID: os.Getuid(), GID: os.Getgid()}
	return f, home, state
}

func TestJobUserStartsThroughHelperWithCredentialAndHome(t *testing.T) {
	f, home, state := jobUserFixture(t)
	f.spec.ExtraEnv = []string{"HOME=/evil", "SWAPOS_STATE_DIR=/evil", "FOO=bar"}
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	sp, _ := f.starter.last()
	if sp.Credential == nil || sp.Credential.Uid != uint32(os.Getuid()) || sp.Credential.Groups == nil || len(sp.Credential.Groups) != 0 {
		t.Fatalf("credential = %+v, want the job uid and an empty non-nil group list", sp.Credential)
	}
	if sp.ExecHelper != "/usr/local/bin/swapos" || sp.Args[0] != "/usr/local/bin/claude" {
		t.Errorf("helper %q args[0] %q", sp.ExecHelper, sp.Args[0])
	}
	if sp.CgroupDir == nil {
		t.Error("job-user process must start inside the cgroup fd")
	}
	last := map[string]string{}
	for _, kv := range sp.Env {
		k, v, _ := strings.Cut(kv, "=")
		last[k] = v // later entries win in an exec environment
	}
	if last["HOME"] != filepath.Join(home, "job1") || last["SWAPOS_STATE_DIR"] != filepath.Join(state, "job1") {
		t.Errorf("HOME/SWAPOS_STATE_DIR = %q / %q, a job spec must not override them", last["HOME"], last["SWAPOS_STATE_DIR"])
	}
	if last["FOO"] != "bar" {
		t.Error("job spec ExtraEnv still applies")
	}
	for _, d := range []string{filepath.Join(home, "job1"), filepath.Join(state, "job1")} {
		fi, err := os.Stat(d)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v mode %v, want 0700", d, err, fi)
		}
	}
}

func TestJobUserRefusedWithoutCgroupFD(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.Cgroups = f.cgs // fakeCgroup.OpenDir returns no fd
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, ErrNoCgroupFD) {
		t.Fatalf("err = %v, want ErrNoCgroupFD", err)
	}
	if len(f.starter.specs) != 0 {
		t.Fatal("no process may be started without a cgroup fd")
	}
}

func TestJobUserProcessOutsideCgroupIsKilled(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	p := &notInCgroupProc{fakeProc{pid: 7, done: make(chan struct{}), exitOnTE: true}}
	st := &oneProcStarter{p: p}
	f.rt.cfg.Starter = st
	err := f.rt.Start(context.Background(), &job.Job{ID: "job1"})
	if !errors.Is(err, ErrNoCgroupFD) {
		t.Fatalf("err = %v, want ErrNoCgroupFD", err)
	}
	if len(p.signals) == 0 || p.signals[0] != syscall.SIGKILL {
		t.Fatalf("signals = %v, want SIGKILL for a process outside its cgroup", p.signals)
	}
}

func TestJobUserNeedsHelper(t *testing.T) {
	f, _, _ := jobUserFixture(t)
	f.rt.cfg.ExecHelper = ""
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err == nil {
		t.Fatal("job_user without a helper binary must fail")
	}
}

func TestExecStarterRefusesJobUserWithoutCgroup(t *testing.T) {
	_, err := ExecStarter{}.Start(ProcSpec{
		Args: []string{"/bin/true"}, ExecHelper: "/bin/true",
		Credential: &syscall.Credential{Uid: 1, Gid: 1, Groups: []uint32{}},
	})
	if !errors.Is(err, ErrNoCgroupFD) {
		t.Fatalf("err = %v, want ErrNoCgroupFD (no fallback start)", err)
	}
}

func TestNoJobUserKeepsEnvAndDirsUntouched(t *testing.T) {
	f := newFixture(t)
	if err := f.rt.Start(context.Background(), &job.Job{ID: "job1"}); err != nil {
		t.Fatal(err)
	}
	sp, _ := f.starter.last()
	if sp.Credential != nil || sp.ExecHelper != "" {
		t.Fatalf("without job_user the process starts directly: %+v", sp)
	}
	for _, kv := range sp.Env {
		if strings.HasPrefix(kv, "HOME=") {
			t.Fatalf("HOME must not be set by the runtime without job dirs: %q", kv)
		}
	}
}
