package creds

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test when f does not return in time: a daemon call that opened
// a FIFO would wait for a writer forever, with the account's lock held.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s blocked", what)
	}
}

// SWAPOS-83 P1: a config dir swapped for a FIFO after the Lstat must not block
// OpenConfigRoot (which holds the account's lock).
func TestOpenConfigRootFIFOSwapDoesNotBlock(t *testing.T) {
	m, _, _, run := newMat(t)
	_, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { testHookAfterLstat = nil; _ = rel() }()
	acct := filepath.Join(run, "a")
	testHookAfterLstat = func(display string) {
		if strings.HasSuffix(display, filepath.Join("a", "config")) {
			testHookAfterLstat = nil
			mustRename(t, filepath.Join(acct, "config"), filepath.Join(acct, "config.real"))
			if err := syscall.Mkfifo(filepath.Join(acct, "config"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	within(t, "OpenConfigRoot", func() {
		cr, err := m.OpenConfigRoot("a")
		if cr != nil {
			cr.Close()
		}
		if !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v, want ErrInsecure", err)
		}
	})
}

// A credentials file swapped for a FIFO after the Lstat must not block ReadConfigFile.
func TestReadConfigFileFIFOSwapDoesNotBlock(t *testing.T) {
	m, _, _, _ := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { testHookAfterLstatFile = nil; _ = rel() }()
	p := filepath.Join(dir, CredentialsFile)
	testHookAfterLstatFile = func(display string) {
		if display == p {
			testHookAfterLstatFile = nil
			_ = os.Remove(p)
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	within(t, "ReadConfigFile", func() {
		if _, err := m.ReadConfigFile("a", CredentialsFile); err == nil {
			t.Error("a FIFO was read")
		}
	})
}

// SWAPOS-83 P5: os.Root follows a symlink that stays inside the root even with
// O_NOFOLLOW; a file swapped for such a link after the Lstat is refused.
func TestReadConfigFileInRootSymlinkSwapRefused(t *testing.T) {
	m, _, _, _ := newMat(t)
	dir, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { testHookAfterLstatFile = nil; _ = rel() }()
	p := filepath.Join(dir, CredentialsFile)
	mustWrite(t, filepath.Join(dir, "decoy"), credV2, 0o600)
	testHookAfterLstatFile = func(display string) {
		if display == p {
			testHookAfterLstatFile = nil
			_ = os.Remove(p)
			mustSymlink(t, "decoy", p)
		}
	}
	if b, err := m.ReadConfigFile("a", CredentialsFile); !errors.Is(err, ErrInsecure) {
		t.Fatalf("read %q, err = %v, want ErrInsecure", b, err)
	}
}

// handOver walks a job-built tree: a subdirectory or file swapped for a FIFO or
// an in-root link after the Lstat must not block or be followed.
func TestHandOverSwapsDoNotBlockOrFollow(t *testing.T) {
	t.Cleanup(func() { testHookAfterLstatFile = nil })
	build := func(t *testing.T) (root *os.Root, dir string) {
		dir = t.TempDir()
		mustMkdir(t, filepath.Join(dir, "sub"), 0o700)
		mustWrite(t, filepath.Join(dir, "sub", "f"), "x", 0o600)
		mustWrite(t, filepath.Join(dir, "decoy"), "y", 0o600)
		r, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r, dir
	}
	t.Run("file swapped for a FIFO", func(t *testing.T) {
		r, dir := build(t)
		p := filepath.Join(dir, "sub", "f")
		testHookAfterLstatFile = func(display string) {
			if display == filepath.Join(dir, "sub", "f") {
				testHookAfterLstatFile = nil
				_ = os.Remove(p)
				_ = syscall.Mkfifo(p, 0o600)
			}
		}
		within(t, "handOver", func() {
			if err := handOver(r, dir, os.Getuid(), -1); !errors.Is(err, ErrInsecure) {
				t.Errorf("err = %v, want ErrInsecure", err)
			}
		})
	})
	t.Run("file swapped for an in-root symlink", func(t *testing.T) {
		r, dir := build(t)
		p := filepath.Join(dir, "sub", "f")
		testHookAfterLstatFile = func(display string) {
			if display == p {
				testHookAfterLstatFile = nil
				_ = os.Remove(p)
				_ = os.Symlink("../decoy", p)
			}
		}
		if err := handOver(r, dir, os.Getuid(), -1); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v, want ErrInsecure", err)
		}
		if fi, _ := os.Stat(filepath.Join(dir, "decoy")); fi.Mode().Perm() != 0o600 {
			t.Errorf("decoy mode changed to %v", fi.Mode().Perm())
		}
	})
}
