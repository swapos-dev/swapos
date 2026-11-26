package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/job"
)

func callHook(hook func(string, string) (*claude.VerifiedDir, error), id, dir string) error {
	vd, err := hook(id, dir)
	if vd != nil {
		vd.File.Close()
	}
	return err
}

// The directory the hook returns is the one it checked: a rename and symlink
// swap after the check (before the agent's exec) does not change where the
// handle points, and the path reported is the real one.
func TestWorkdirRecorderReturnsTheVerifiedHandle(t *testing.T) {
	s := newStore(t)
	hook := workdirRecorder(s)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	parentDir, other := filepath.Join(base, "p"), filepath.Join(base, "other")
	child := filepath.Join(parentDir, "sub")
	os.MkdirAll(child, 0o755)
	os.MkdirAll(other, 0o755)
	addJob(t, s, "p", "", job.RunSpec{Dir: parentDir})
	addJob(t, s, "c", "p", job.RunSpec{Dir: child, InsideParent: true})
	if err := callHook(hook, "p", parentDir); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "alias")
	os.Symlink(child, link) // the job-visible name is a symlink
	vd, err := hook("c", link)
	if err != nil {
		t.Fatal(err)
	}
	defer vd.File.Close()
	if vd.Path != child {
		t.Errorf("path = %q, want the resolved %q", vd.Path, child)
	}
	want, _ := os.Stat(child)
	// The swap: rename sub away and plant a symlink to a sibling tree.
	if err := os.Rename(child, child+".gone"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, child); err != nil {
		t.Fatal(err)
	}
	if got, err := vd.File.Stat(); err != nil || !os.SameFile(want, got) {
		t.Errorf("the handle moved with the swap: %v %v", got, err)
	}
	if got, _ := os.Stat(child); os.SameFile(want, got) {
		t.Fatal("test setup: the path still leads to the old directory")
	}
	// Another start sees the swap and refuses (the path now leaves the parent).
	if err := callHook(hook, "c", child); !refusedErr(err) {
		t.Errorf("start after the swap: %v", err)
	}
}

// A store error is an error (the runtime retries), never "not confined".
func TestWorkdirRecorderFailsClosedOnStoreErrors(t *testing.T) {
	s, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	addJob(t, s, "c", "p", job.RunSpec{Dir: dir, InsideParent: true})
	hook := workdirRecorder(s)
	if err := callHook(hook, "c", dir); !refusedErr(err) { // parent not recorded: refused
		t.Fatalf("setup: %v", err)
	}
	s.Close()
	err = callHook(hook, "c", dir)
	if err == nil || refusedErr(err) {
		t.Errorf("closed store: %v, want a retryable error", err)
	}
}

func TestCheckJobSocketDirWithJobUser(t *testing.T) {
	base := t.TempDir()
	admin := filepath.Join(base, "run", "swaposd.sock")
	os.MkdirAll(filepath.Dir(admin), 0o755)
	// Shared with the admin socket: fine without a job user, refused with one.
	shared := filepath.Join(filepath.Dir(admin), "job.sock")
	if err := checkJobSocketDir(shared, admin, false); err != nil {
		t.Errorf("no job user: %v", err)
	}
	if err := checkJobSocketDir(shared, admin, true); err == nil {
		t.Error("with job_user the job socket must not share the admin socket's directory")
	}
	if err := checkJobSocketDir(filepath.Join(base, "run", "job", "job.sock"), admin, true); err != nil {
		t.Errorf("own directory: %v", err)
	}
	// A symlinked directory is refused, however harmless its target.
	real := filepath.Join(base, "real")
	os.Mkdir(real, 0o755)
	link := filepath.Join(base, "lnk")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := checkJobSocketDir(filepath.Join(link, "job.sock"), admin, false); err == nil {
		t.Error("a symlinked job socket directory must be refused")
	}
}
