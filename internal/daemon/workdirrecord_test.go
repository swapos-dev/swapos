package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/job"
)

func newStore(t *testing.T) *job.Store {
	t.Helper()
	s, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addJob(t *testing.T, s *job.Store, id, parent string, spec job.RunSpec) {
	t.Helper()
	j := &job.Job{ID: id, ParentID: parent, State: job.Running, CreatedAt: time.Now()}
	if err := s.SaveWithSpec(context.Background(), j, spec); err != nil {
		t.Fatal(err)
	}
}

func refusedErr(err error) bool { return errors.Is(err, claude.ErrWorkdirRefused) }

func TestStoreWorkdirRecordKeepsTheFirst(t *testing.T) {
	s := newStore(t)
	addJob(t, s, "a", "", job.RunSpec{Dir: "/x"})
	ctx := context.Background()
	if _, err := s.Workdir(ctx, "a"); !errors.Is(err, job.ErrNotFound) {
		t.Fatal(err)
	}
	s.SaveWorkdir(ctx, "a", job.Workdir{Path: "/one", Dev: 1<<63 + 5, Ino: 7})
	s.SaveWorkdir(ctx, "a", job.Workdir{Path: "/two", Dev: 2, Ino: 3})
	w, err := s.Workdir(ctx, "a")
	if err != nil || w.Path != "/one" || w.Dev != 1<<63+5 || w.Ino != 7 {
		t.Errorf("%+v %v", w, err)
	}
}

func TestWorkdirRecorder(t *testing.T) {
	s := newStore(t)
	hook := workdirRecorder(s)
	rec := func(id, dir string) error {
		vd, err := hook(id, dir)
		if vd != nil {
			vd.File.Close()
		}
		return err
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	parentDir := filepath.Join(base, "repo")
	childDir := filepath.Join(parentDir, "sub")
	other := filepath.Join(base, "other")
	for _, d := range []string{childDir, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	addJob(t, s, "p", "", job.RunSpec{Dir: parentDir, Prompt: "x"})
	addJob(t, s, "c", "p", job.RunSpec{Dir: childDir, Prompt: "x", InsideParent: true})
	addJob(t, s, "e", "p", job.RunSpec{Dir: other, Prompt: "x", InsideParent: true})
	addJob(t, s, "free", "p", job.RunSpec{Dir: other, Prompt: "x"}) // admin-submitted: not confined

	// A child cannot start before its parent has (no record to compare with).
	if err := rec("c", childDir); !refusedErr(err) {
		t.Errorf("child before parent: %v", err)
	}
	// First start records; restarts see the same directory.
	for i := 0; i < 2; i++ {
		if err := rec("p", parentDir); err != nil {
			t.Fatalf("parent start %d: %v", i, err)
		}
	}
	if w, err := s.Workdir(context.Background(), "p"); err != nil || w.Path != parentDir || w.Ino == 0 {
		t.Fatalf("record %+v %v", w, err)
	}
	if err := rec("c", childDir); err != nil {
		t.Errorf("child inside the parent: %v", err)
	}
	if err := rec("e", other); !refusedErr(err) {
		t.Errorf("child outside the parent: %v", err)
	}
	if err := rec("free", other); err != nil {
		t.Errorf("unconfined job: %v", err)
	}

	// The child's path now resolves elsewhere through a symlink: refused at its start.
	hop := filepath.Join(parentDir, "hop")
	os.Symlink(other, hop)
	addJob(t, s, "h", "p", job.RunSpec{Dir: hop, Prompt: "x", InsideParent: true})
	if err := rec("h", hop); !refusedErr(err) {
		t.Errorf("symlink out of the parent: %v", err)
	}

	// The job's own directory replaced by another one: refused at the next start.
	moved := parentDir + ".old"
	if err := os.Rename(parentDir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rec("p", parentDir); !refusedErr(err) {
		t.Errorf("replaced workdir at restart: %v", err)
	}
	// And a child of that parent does not start against the swapped base either.
	os.MkdirAll(filepath.Join(parentDir, "sub"), 0o755)
	if err := rec("c", filepath.Join(parentDir, "sub")); !refusedErr(err) {
		t.Errorf("child under a replaced parent dir: %v", err)
	}
	// A dir that cannot be resolved is refused, not retried.
	if err := rec("p", filepath.Join(base, "gone")); !refusedErr(err) {
		t.Errorf("missing dir: %v", err)
	}
}

func TestCheckJobSocketDir(t *testing.T) {
	base := t.TempDir()
	admin := filepath.Join(base, "run", "swaposd.sock")
	mk := func(p string, files ...string) string {
		os.MkdirAll(p, 0o755)
		for _, f := range files {
			os.WriteFile(filepath.Join(p, f), nil, 0o600)
		}
		return p
	}
	mk(filepath.Dir(admin), "swaposd.sock")
	for _, tc := range []struct {
		name, path string
		ok         bool
	}{
		{"new dir", filepath.Join(base, "run", "job", "job.sock"), true},
		{"existing empty dir", filepath.Join(mk(filepath.Join(base, "e")), "job.sock"), true},
		{"dir with a stale socket", filepath.Join(mk(filepath.Join(base, "s"), "job.sock"), "job.sock"), true},
		{"dir with other files", filepath.Join(mk(filepath.Join(base, "o"), "passwd"), "job.sock"), false},
		{"admin's dir, only the admin socket", filepath.Join(filepath.Dir(admin), "job.sock"), true},
		{"/run", "/run/job.sock", false},
		{"/", "/job.sock", false},
		{"/tmp", "/tmp/job.sock", false},
		{"/var/run", "/var/run/job.sock", false},
		{"/etc", "/etc/job.sock", false},
		{"/usr", "/usr/job.sock", false},
		{"/var", "/var/job.sock", false},
		{"below /tmp", "/tmp/jobs/job.sock", false},
		{"below /etc", "/etc/swapos/job.sock", false},
		{"below /run", "/run/job/job.sock", false},
		{"/run/swapos/job", "/run/swapos/job/job.sock", true},
		{"two below a system dir", "/tmp/a/b/job.sock", true},
	} {
		if err := checkJobSocketDir(tc.path, admin, false); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// The default root layout is accepted next to the default admin socket.
	if err := checkJobSocketDir(DefaultJobSocket, "/run/swapos/swaposd.sock", true); err != nil {
		t.Error(err)
	}
	// The shared directory of a non-root daemon under /tmp is the admin's own and stays allowed.
	tmpAdmin := "/tmp/swapos-1000/swaposd.sock"
	if err := checkJobSocketDir("/tmp/swapos-1000/job.sock", tmpAdmin, false); err != nil {
		t.Errorf("shared admin dir: %v", err)
	}
}
