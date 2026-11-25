package creds

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func timeNow() time.Time { return time.Now() }

func openAccountForTest(m *Materializer, account string) (*os.Root, *os.Root, error) {
	rr, err := m.openRunRoot(false)
	if err != nil {
		return nil, nil, err
	}
	defer rr.Close()
	return m.openAccount(rr, account, false, noJob)
}

// realUID is the uid that owns every file the tests create. Tests that need a
// "job" owner use it as the job uid and make the daemon euid something else.
func realUID() int { return os.Getuid() }

func fileUID(t *testing.T, p string) int {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return int(fi.Sys().(*syscall.Stat_t).Uid)
}

func TestAcquireLayoutAndRefcount(t *testing.T) {
	m, _, root, run := newMat(t)
	dir, rel1, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(run, "a", "config") || dir != m.ConfigDir("a") || m.AccountDir("a") != filepath.Join(run, "a") {
		t.Fatalf("dir = %s", dir)
	}
	if mustRead(t, filepath.Join(dir, CredentialsFile)) != credV1 {
		t.Error("credentials not materialized")
	}
	for _, d := range []string{filepath.Join(run, "a"), dir} {
		fi, _ := os.Stat(d)
		if fi.Mode().Perm() != 0o700 || fileUID(t, d) != realUID() {
			t.Errorf("%s mode %04o", d, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(run); fi.Mode().Perm() != 0o711 {
		t.Errorf("run dir mode %04o, want 0711 (the job must reach its dir)", fi.Mode().Perm())
	}

	dir2, rel2, err := m.Acquire(ctx, "a", realUID())
	if err != nil || dir2 != dir {
		t.Fatalf("second acquire: %s %v", dir2, err)
	}
	if _, _, err := m.Acquire(ctx, "a", realUID()+1); err == nil {
		t.Error("a second job uid on the same account was accepted")
	}
	// a job refreshes the token in place
	mustWrite(t, filepath.Join(dir, CredentialsFile), credV2, 0o600)

	if err := rel1(); err != nil {
		t.Fatal(err)
	}
	if err := rel1(); err != nil { // idempotent: does not drop the other job's reference
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatal("run copy removed while a job still holds it")
	}
	if err := m.Remove("a"); !errors.Is(err, ErrInUse) {
		t.Errorf("Remove while in use = %v", err)
	}
	if err := m.Discard("a"); !errors.Is(err, ErrInUse) {
		t.Errorf("Discard while in use = %v", err)
	}
	if err := rel2(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(run, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Error("run copy kept after the last release")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("refreshed token not synced back on the last release")
	}
	// materialized again for the next job
	dir3, rel3, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(dir3, CredentialsFile)) != credV2 {
		t.Error("next job did not get the refreshed login")
	}
	if err := rel3(); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireWithoutJobUserKeepsDaemonOwner(t *testing.T) {
	m, _, _, run := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", -1)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(run); fi.Mode().Perm() != 0o700 {
		t.Errorf("run dir mode %04o: opened without a job user", fi.Mode().Perm())
	}
	if err := rel(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Error("copy kept")
	}
}

// A job owns the run copy: its refresh write-back (a file owned by a uid other
// than the daemon's) is synced, never deleted. Without the acquire, the same
// file is a foreign owner.
func TestJobOwnedFilesAreSyncedNotDeleted(t *testing.T) {
	m, _, root, run := newMat(t)
	// As root the job is a real second uid; otherwise it is the test's own uid
	// (the owner rule is then trivially met, the flow is still checked).
	job := realUID()
	if os.Geteuid() == 0 {
		job = 12345
	}
	dir, rel, err := m.Acquire(ctx, "a", job)
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		for _, p := range []string{filepath.Join(run, "a"), dir, filepath.Join(dir, CredentialsFile), filepath.Join(dir, ProfileFile)} {
			if fileUID(t, p) != job {
				t.Errorf("%s is not owned by the job uid", p)
			}
		}
	}
	// the job (Claude Code) refreshes the token: a file it owns
	jobWrite := func(data string) {
		p := filepath.Join(dir, CredentialsFile)
		mustWrite(t, p, data, 0o600)
		if os.Geteuid() == 0 {
			if err := os.Lchown(p, job, -1); err != nil {
				t.Fatal(err)
			}
		}
	}
	jobWrite(credV2)
	if _, err := m.Sync(ctx, "a"); err != nil {
		t.Fatalf("Sync of a job-owned run copy: %v", err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Fatal("not synced")
	}
	jobWrite(credV3)
	if err := rel(); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV3 {
		t.Error("write-back lost on release")
	}
	if _, err := os.Lstat(filepath.Join(run, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Error("copy kept")
	}
}

// A file owned by a uid that is neither the daemon nor the job blocks Remove.
func TestForeignOwnerBlocksRemoveAfterRelease(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a file with a third owner")
	}
	m, _, root, run := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", 12345)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, CredentialsFile)
	mustWrite(t, p, credV2, 0o600)
	if err := os.Lchown(p, 54321, -1); err != nil {
		t.Fatal(err)
	}

	err = rel()
	if !errors.Is(err, ErrInsecure) {
		t.Fatalf("release = %v, want ErrInsecure", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, CredentialsFile)); err != nil {
		t.Error("run copy deleted although its owner is wrong")
	}
	if m.InsecureCount() == 0 || m.Insecure()["a"] == nil {
		t.Error("alert state not set")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
		t.Error("credentials of an untrusted owner were stored")
	}
	_ = run
}

func TestInsecureModeBlocksLastRelease(t *testing.T) {
	m, _, root, run := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, CredentialsFile), credV2, 0o600)
	if err := os.Chmod(filepath.Join(dir, ProfileFile), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := rel(); !errors.Is(err, ErrInsecure) {
		t.Fatalf("release = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
		t.Fatal("run copy deleted")
	}
	if m.InsecureCount() != 1 {
		t.Errorf("count = %d", m.InsecureCount())
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("the valid token was not stored")
	}
	// the next job is refused until an operator looks at it
	if _, _, err := m.Acquire(ctx, "a", realUID()); !errors.Is(err, ErrInsecure) {
		t.Errorf("Acquire over an insecure copy = %v", err)
	}
	if err := m.Discard("a"); err != nil {
		t.Fatal(err)
	}
	if len(m.Insecure()) != 0 {
		t.Error("alert state kept")
	}
	if _, rel, err := m.Acquire(ctx, "a", realUID()); err != nil {
		t.Fatal(err)
	} else if err := rel(); err != nil {
		t.Fatal(err)
	}
}

func TestPlantedSymlinksStayInside(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	mustWrite(t, secret, "keep", 0o644)
	untouched := func(t *testing.T) {
		t.Helper()
		fi, err := os.Stat(secret)
		if err != nil || fi.Mode().Perm() != 0o644 || mustRead(t, secret) != "keep" {
			t.Errorf("a file outside the run copy was changed (%v)", err)
		}
		ents, _ := os.ReadDir(outside)
		if len(ents) != 1 {
			t.Errorf("files were created outside: %d entries", len(ents))
		}
	}
	t.Run("account dir is a symlink", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, run, 0o700)
		if err := os.Symlink(outside, filepath.Join(run, "a")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := m.Acquire(ctx, "a", realUID()); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
		untouched(t)
	})
	t.Run("config dir is a symlink", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, filepath.Join(run, "a"), 0o700)
		if err := os.Symlink(outside, filepath.Join(run, "a", "config")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := m.Acquire(ctx, "a", realUID()); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
		untouched(t)
	})
	t.Run("links inside the copy are re-owned, not followed", func(t *testing.T) {
		m, _, _, run := newMat(t)
		cfg := filepath.Join(run, "a", "config")
		mustMkdir(t, cfg, 0o700)
		for _, p := range []string{
			filepath.Join(cfg, "projects"),
			filepath.Join(cfg, "file-history"),
			filepath.Join(run, "a", "config.lock"),
			filepath.Join(cfg, CredentialsFile),
			filepath.Join(cfg, ".oauth_refresh.lock"),
		} {
			if err := os.Symlink(outside, p); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(secret, filepath.Join(cfg, "link-to-file")); err != nil {
			t.Fatal(err)
		}
		_, rel, err := m.Acquire(ctx, "a", realUID())
		if !errors.Is(err, ErrInsecure) { // the planted credentials link
			t.Fatalf("err = %v", err)
		}
		_ = rel
		untouched(t)
		if err := m.Discard("a"); err != nil {
			t.Fatal(err)
		}
		untouched(t)
	})
	t.Run("links the job leaves behind do not follow into Remove", func(t *testing.T) {
		m, _, _, run := newMat(t)
		dir, rel, err := m.Acquire(ctx, "a", realUID())
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"projects", "file-history"} {
			if err := os.Symlink(outside, filepath.Join(dir, n)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(outside, filepath.Join(run, "a", "config.lock")); err != nil {
			t.Fatal(err)
		}
		if err := rel(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(run, "a")); !errors.Is(err, os.ErrNotExist) {
			t.Error("copy kept")
		}
		untouched(t)
	})
}

func TestAcquireConcurrent(t *testing.T) {
	m, _, root, run := newMat(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dir, rel, err := m.Acquire(ctx, "a", realUID())
			if err != nil {
				t.Error(err)
				return
			}
			if mustRead(t, filepath.Join(dir, ProfileFile)) == "" {
				t.Error("empty profile")
			}
			if err := rel(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if _, err := os.Lstat(filepath.Join(run, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Error("copy kept")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
		t.Error("source changed")
	}
}

func TestRefreshLockPathsFollowADR0014(t *testing.T) {
	m, _, _, run := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", -1)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if dir != filepath.Join(run, "a", "config") {
		t.Fatal(dir)
	}
	if ccRefreshLock != ".oauth_refresh.lock" || configName+ccDirLockSfx != "config.lock" {
		t.Errorf("lock names: %s %s", ccRefreshLock, configName+ccDirLockSfx)
	}
	// a held Claude Code lock dir at the ADR-0014 paths makes the account busy
	ac, ar, err := openAccountForTest(m, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	defer ar.Close()
	release, busy, err := takeCCLocks(ac, ar, timeNow())
	if err != nil || busy {
		t.Fatalf("busy=%v err=%v", busy, err)
	}
	for _, p := range []string{filepath.Join(run, "a", "config", ".oauth_refresh.lock"), filepath.Join(run, "a", "config.lock")} {
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
			t.Errorf("lock dir %s: %v", p, err)
		}
	}
	if _, busy, _ := takeCCLocks(ac, ar, timeNow()); !busy {
		t.Error("second take should be busy")
	}
	release()
}
