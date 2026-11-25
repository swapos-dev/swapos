package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account/creds"
)

type leftoverEnv struct {
	cfg     *Config
	credDir string
	runDir  string
	log     *bytes.Buffer
	uid     int // job uid for the test: a real foreign uid when root, else -1
}

func (e *leftoverEnv) mat() *creds.Materializer {
	return &creds.Materializer{RunDir: e.runDir, Source: &creds.FileSource{Dir: e.credDir}}
}

func newLeftoverEnv(t *testing.T) *leftoverEnv {
	t.Helper()
	work := t.TempDir()
	_, credDir, runDir := poolFiles(t, work, matYAML, "a")
	e := &leftoverEnv{credDir: credDir, runDir: runDir, log: &bytes.Buffer{}, uid: -1}
	e.cfg = &Config{AccountsRunDir: runDir, CredentialsDir: credDir}
	if os.Geteuid() == 0 {
		e.uid = 4242431 // a copy handed to this uid is what a crashed daemon leaves
	}
	return e
}

func (e *leftoverEnv) logger() *slog.Logger { return slog.New(slog.NewTextHandler(e.log, nil)) }

func (e *leftoverEnv) leaveCopyBehind(t *testing.T) {
	t.Helper()
	// "The old daemon": acquires, hands the copy to the job uid, then dies without
	// releasing. Its in-memory state is gone with it.
	if _, _, err := e.mat().Acquire(context.Background(), "a", e.uid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(e.runDir, "a", "config", ".credentials.json")); err != nil {
		t.Fatalf("setup: no run copy: %v", err)
	}
}

func notPopulated(*Config) (bool, bool, error) { return false, true, nil }

// Finding 3: a run copy a crashed daemon left job-owned makes the next start's
// Prepare fail as insecure and keeps live tokens readable by the job user. It is
// adopted and removed before the pool starts.
func TestLeftoverJobOwnedRunCopyIsRemovedAtStart(t *testing.T) {
	e := newLeftoverEnv(t)
	e.leaveCopyBehind(t)

	fresh := e.mat() // the new daemon: no acquisition state
	if e.uid >= 0 {
		if _, err := fresh.Prepare(context.Background(), "a"); !errors.Is(err, creds.ErrInsecure) {
			t.Fatalf("setup check: Prepare on a job-owned leftover = %v, want ErrInsecure", err)
		}
	}
	sweepLeftoverRunCopies(context.Background(), fresh, e.cfg, e.uid, notPopulated, e.logger())

	if _, err := os.Lstat(filepath.Join(e.runDir, "a")); !os.IsNotExist(err) {
		t.Fatalf("leftover copy still there: %v", err)
	}
	if !strings.Contains(e.log.String(), "removed a leftover account run copy") {
		t.Fatalf("what was done must be logged:\n%s", e.log)
	}
	if _, err := os.Stat(filepath.Join(e.credDir, "a", ".credentials.json")); err != nil {
		t.Fatalf("the credential source lost the login: %v", err)
	}
	if _, err := fresh.Prepare(context.Background(), "a"); err != nil {
		t.Fatalf("the account must materialize afresh after the sweep: %v", err)
	}
}

// A token the job refreshed in the leftover copy is synced back, not lost.
func TestLeftoverSweepSyncsARefreshedTokenBack(t *testing.T) {
	e := newLeftoverEnv(t)
	login := func(access, refresh string, in time.Duration) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":%q,"expiresAt":%d,"scopes":["user:profile","user:inference"]}}`,
			access, refresh, time.Now().Add(in).UnixMilli())
	}
	src := filepath.Join(e.credDir, "a", ".credentials.json")
	if err := os.WriteFile(src, []byte(login(testToken, "r1", time.Hour)), 0o600); err != nil {
		t.Fatal(err)
	}
	e.leaveCopyBehind(t)
	run := filepath.Join(e.runDir, "a", "config", ".credentials.json")
	refreshed := login(testToken+"-new", "r2", 8*time.Hour)
	if err := os.WriteFile(run, []byte(refreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	if e.uid >= 0 {
		if err := os.Chown(run, e.uid, e.uid); err != nil {
			t.Fatal(err)
		}
	}
	sweepLeftoverRunCopies(context.Background(), e.mat(), e.cfg, e.uid, notPopulated, e.logger())
	if _, err := os.Lstat(filepath.Join(e.runDir, "a")); !os.IsNotExist(err) {
		t.Fatalf("copy still there: %v\n%s", err, e.log)
	}
	b, err := os.ReadFile(filepath.Join(e.credDir, "a", ".credentials.json"))
	if err != nil || !strings.Contains(string(b), "r2") {
		t.Fatalf("the refreshed login did not reach the source: %v %s", err, b)
	}
}

func TestLeftoverSweepWaitsWhileAJobCgroupHasProcesses(t *testing.T) {
	e := newLeftoverEnv(t)
	e.leaveCopyBehind(t)
	for name, f := range map[string]func(*Config) (bool, bool, error){
		"populated":  func(*Config) (bool, bool, error) { return true, true, nil },
		"unreadable": func(*Config) (bool, bool, error) { return false, true, errors.New("EACCES") },
	} {
		sweepLeftoverRunCopies(context.Background(), e.mat(), e.cfg, e.uid, f, e.logger())
		if _, err := os.Lstat(filepath.Join(e.runDir, "a", "config")); err != nil {
			t.Fatalf("%s: the copy of a live job was touched: %v", name, err)
		}
	}
	if !strings.Contains(e.log.String(), "kept") {
		t.Fatalf("the skip must be logged:\n%s", e.log)
	}
}

func TestLeftoverSweepWithoutCgroupsOnlyWhenJobsAreIsolated(t *testing.T) {
	e := newLeftoverEnv(t)
	e.leaveCopyBehind(t)
	unknown := func(*Config) (bool, bool, error) { return false, false, nil }
	if e.uid < 0 {
		// Jobs share the daemon uid and nothing can say whether one runs: leave it.
		sweepLeftoverRunCopies(context.Background(), e.mat(), e.cfg, e.uid, unknown, e.logger())
		if _, err := os.Lstat(filepath.Join(e.runDir, "a", "config")); err != nil {
			t.Fatalf("swept without knowing whether a job runs: %v", err)
		}
		return
	}
	// With a job user every job needs its cgroup, so with cgroups off none runs.
	sweepLeftoverRunCopies(context.Background(), e.mat(), e.cfg, e.uid, unknown, e.logger())
	if _, err := os.Lstat(filepath.Join(e.runDir, "a")); !os.IsNotExist(err) {
		t.Fatalf("copy not removed: %v", err)
	}
}

func TestLeftoverTamperedCopyIsKeptAndReported(t *testing.T) {
	e := newLeftoverEnv(t)
	e.leaveCopyBehind(t)
	run := filepath.Join(e.runDir, "a", "config", ".credentials.json")
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", run); err != nil { // a job swapped it for a link
		t.Fatal(err)
	}
	m := e.mat()
	sweepLeftoverRunCopies(context.Background(), m, e.cfg, e.uid, notPopulated, e.logger())
	if _, err := os.Lstat(filepath.Join(e.runDir, "a", "config")); err != nil {
		t.Fatalf("a tampered copy must be kept for the operator: %v", err)
	}
	if !strings.Contains(e.log.String(), "ALERT") || !strings.Contains(e.log.String(), "level=ERROR") {
		t.Fatalf("expected an error-level alert:\n%s", e.log)
	}
	if m.InsecureCount() == 0 {
		t.Error("the insecure counter (the alert source) did not grow")
	}
}

func TestLeftoverSweepWithNoRunDirIsQuiet(t *testing.T) {
	e := newLeftoverEnv(t)
	e.cfg.AccountsRunDir = filepath.Join(t.TempDir(), "none")
	sweepLeftoverRunCopies(context.Background(), e.mat(), e.cfg, e.uid, notPopulated, e.logger())
	if e.log.Len() != 0 {
		t.Fatalf("log:\n%s", e.log)
	}
}

// --- finding 5: the lock dir -----------------------------------------------------

func TestEnsureLockDir(t *testing.T) {
	me := uint32(os.Getuid())
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ensureLockDir(state, fakeUID, fakeGID); err != nil {
		t.Fatal(err)
	}
	locks := filepath.Join(state, "locks")
	if fi, err := os.Stat(locks); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v, want 0700", fi, err)
	}
	// An existing but loosened one is tightened, not trusted.
	if err := os.Chmod(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureLockDir(state, fakeUID, fakeGID); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(locks); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}

	// A symlink at locks is refused and its target left alone.
	target := t.TempDir()
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	s2 := t.TempDir()
	if err := os.Symlink(target, filepath.Join(s2, "locks")); err != nil {
		t.Fatal(err)
	}
	if err := ensureLockDir(s2, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked locks: %v", err)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o755 {
		t.Fatalf("the symlink target was chmodded to %v", fi.Mode().Perm())
	}

	// A state dir the job user could write (or that it owns) is refused outright.
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := ensureLockDir(open, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "state_dir") {
		t.Fatalf("job-writable state dir: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(open, "locks")); err == nil {
		t.Fatal("locks was created in a job-writable state dir")
	}
	if err := ensureLockDir(state, me, fakeGID); err == nil {
		t.Fatal("a state dir owned by the job uid must be refused")
	}
	asRoot(t, int(me)+1)
	if err := ensureLockDir(state, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "owned by the daemon") {
		t.Fatalf("foreign-owned state dir: %v", err)
	}
}
