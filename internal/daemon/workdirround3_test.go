package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

// jobOwned returns a job uid, a directory owned by it and a directory that is
// not: as root the first is chowned away from root, otherwise it is the test's
// own and the second a root-owned system directory.
func jobOwned(t *testing.T) (uid uint32, own, foreign string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	own = filepath.Join(base, "work")
	if err := os.Mkdir(own, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		return uint32(os.Getuid()), own, "/usr"
	}
	foreign = filepath.Join(base, "rootonly", "target")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Dir(foreign), 0o700)
	if err := os.Chown(own, 12345, 12345); err != nil {
		t.Skipf("cannot chown: %v", err)
	}
	return 12345, own, foreign
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// The directory is swapped for a symlink to a directory the job uid does not own
// between the check by path (CheckWorkdir) and the open (OnWorkdir).
func TestWorkdirSwappedBetweenCheckAndOpenIsRefused(t *testing.T) {
	uid, own, foreign := jobOwned(t)
	s := newStore(t)
	addJob(t, s, "v", "", job.RunSpec{Dir: own})
	check := workdirChecker(uid, quiet)
	hook := workdirRecorder(s, jobOwnedVet(uid, quiet))

	if err := check(own); err != nil { // step one passes
		t.Fatalf("setup: %v", err)
	}
	if err := os.Rename(own, own+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, own); err != nil {
		t.Fatal(err)
	}
	vd, err := hook("v", own) // step two
	if vd != nil {
		vd.File.Close()
		t.Errorf("a handle on %q was returned", vd.Path)
	}
	if !refusedErr(err) || !strings.Contains(err.Error(), ErrWorkdirNotJobOwned.Error()) || strings.Contains(err.Error(), foreign) {
		t.Errorf("err = %v, want the generic refusal", err)
	}
	if w, err := s.Workdir(context.Background(), "v"); !errors.Is(err, job.ErrNotFound) {
		t.Errorf("the foreign directory was recorded: %+v %v", w, err)
	}
	// Put back, it is accepted and recorded.
	os.Remove(own)
	os.Rename(own+".moved", own)
	if err := callHook(hook, "v", own); err != nil {
		t.Errorf("own directory: %v", err)
	}
}

func TestJobOwnedVetChecksTheOpenedDirectory(t *testing.T) {
	uid, own, foreign := jobOwned(t)
	vet := jobOwnedVet(uid, quiet)
	open := func(dir, claimed string) *claude.VerifiedDir {
		f, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return &claude.VerifiedDir{File: f, Path: claimed}
	}
	if err := vet(open(own, own)); err != nil {
		t.Fatalf("own: %v", err)
	}
	// The handle's owner counts, whatever the path says.
	if err := vet(open(foreign, own)); !refusedErr(err) {
		t.Errorf("foreign handle behind an own path: %v", err)
	}
	// The path must still be the directory held open.
	second := own + "2"
	os.Mkdir(second, 0o755)
	os.Chown(second, int(uid), -1)
	if err := vet(open(own, second)); !refusedErr(err) {
		t.Errorf("path leads to another directory: %v", err)
	}
	// The git directory behind the opened one is checked too.
	if err := os.Symlink(foreign, filepath.Join(own, ".git")); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		os.Lchown(filepath.Join(own, ".git"), int(uid), -1)
	}
	if err := vet(open(own, own)); !refusedErr(err) {
		t.Errorf("foreign git directory: %v", err)
	}
}

// faultyStore fails exactly one of the reads of the hook.
type faultyStore struct {
	*job.Store
	specErr   error
	workdirOf string // Workdir(this id) fails
}

func (f faultyStore) Spec(ctx context.Context, id string) (job.RunSpec, error) {
	if f.specErr != nil {
		return job.RunSpec{}, f.specErr
	}
	return f.Store.Spec(ctx, id)
}

func (f faultyStore) Workdir(ctx context.Context, id string) (job.Workdir, error) {
	if id == f.workdirOf {
		return job.Workdir{}, errors.New("database is locked")
	}
	return f.Store.Workdir(ctx, id)
}

// A failing read of the spec or of the parent's record is an error to retry,
// never "not confined" and never a permanent refusal. The child here lies
// outside its parent, so passing would be the breach.
func TestWorkdirRecorderStoreErrorsFailClosed(t *testing.T) {
	s := newStore(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	parent, outside := filepath.Join(base, "p"), filepath.Join(base, "outside")
	os.Mkdir(parent, 0o755)
	os.Mkdir(outside, 0o755)
	addJob(t, s, "p", "", job.RunSpec{Dir: parent})
	addJob(t, s, "c", "p", job.RunSpec{Dir: outside, InsideParent: true})
	if err := callHook(workdirRecorder(s), "p", parent); err != nil {
		t.Fatal(err)
	}
	for name, fs := range map[string]faultyStore{
		"spec":             {Store: s, specErr: errors.New("database is locked")},
		"parent's workdir": {Store: s, workdirOf: "p"},
	} {
		vd, err := workdirRecorder(fs)("c", outside)
		if vd != nil {
			vd.File.Close()
		}
		if vd != nil || err == nil || refusedErr(err) || !strings.Contains(err.Error(), "database is locked") {
			t.Errorf("%s fails: dir %v, err %v; want a retryable error and no directory", name, vd, err)
		}
	}
	// With a working store the same start is refused for good.
	if err := callHook(workdirRecorder(s), "c", outside); !refusedErr(err) {
		t.Errorf("outside the parent: %v", err)
	}
}

func TestWorkdirRecorderRefusesAMovedDirectory(t *testing.T) {
	s := newStore(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	os.Mkdir(a, 0o755)
	addJob(t, s, "j", "", job.RunSpec{Dir: a})
	hook := workdirRecorder(s)
	if err := callHook(hook, "j", a); err != nil {
		t.Fatal(err)
	}
	// Same inode, new path: the session is filed under the old one.
	os.Rename(a, b)
	os.Symlink(b, a)
	if err := callHook(hook, "j", a); !refusedErr(err) {
		t.Errorf("moved directory: %v", err)
	}
}

// The daemon's own wiring: the logs route reads the transcript of a job whose
// dir was given through a symlink with a trailing slash.
func TestDaemonReadsTheTranscriptOfASymlinkedWorkdir(t *testing.T) {
	r := start(t, true, 0)
	real, _ := filepath.EvalSymlinks(t.TempDir())
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := r.client.Submit(ctx, api.SubmitRequest{ID: "linked", Spec: job.RunSpec{Dir: link + "/", Prompt: "-hi"}}); err != nil {
		t.Fatal(err)
	}
	v := r.waitState(t, "linked", "done")
	dir := filepath.Join(r.cfg.SessionStore, claude.Slug(real))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, v.Session+".jsonl"), []byte("the-transcript-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := r.client.Logs(ctx, "linked", 10)
	if err != nil || !strings.Contains(got, "the-transcript-line") {
		t.Errorf("logs = %q, %v", got, err)
	}
}

// The daemon's wiring: with a job user, the hook itself refuses a directory the
// job uid does not own and records nothing; without one it does not ask.
func TestWorkdirHookVetsOnlyWithAJobUser(t *testing.T) {
	uid, own, foreign := jobOwned(t)
	s := newStore(t)
	addJob(t, s, "isolated", "", job.RunSpec{Dir: foreign})
	addJob(t, s, "shared", "", job.RunSpec{Dir: foreign})

	hook := workdirHook(s, &jobIsolation{User: &claude.JobUser{UID: uid, GID: uid}}, quiet)
	if err := callHook(hook, "isolated", foreign); !refusedErr(err) {
		t.Errorf("job user, foreign directory: %v, want a refusal", err)
	}
	if w, err := s.Workdir(context.Background(), "isolated"); !errors.Is(err, job.ErrNotFound) {
		t.Errorf("the foreign directory was recorded: %+v %v", w, err)
	}
	if err := callHook(hook, "isolated", own); err != nil {
		t.Errorf("job user, own directory: %v", err)
	}
	if err := callHook(workdirHook(s, nil, quiet), "shared", foreign); err != nil {
		t.Errorf("no job user: %v", err)
	}
}
