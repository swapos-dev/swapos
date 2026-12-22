//go:build unix

package safeopen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func newRoot(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return dir, r
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// within fails the test when f does not return in time (a FIFO would block it).
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("call blocked")
	}
}

func TestReadFileRegular(t *testing.T) {
	dir, r := newRoot(t)
	write(t, filepath.Join(dir, "a", "b", "f"), "hello")
	b, err := ReadFile(r, "a/b/f", 100)
	if err != nil || string(b) != "hello" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestSymlinkInsideTheRootIsRefused(t *testing.T) {
	dir, r := newRoot(t)
	write(t, filepath.Join(dir, "real", "f"), "secret")
	if err := os.Symlink("real/f", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	// os.Root alone would follow both (they stay inside the root).
	if _, _, err := OpenFile(r, "link"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("file symlink inside the root: %v", err)
	}
	if _, _, err := OpenFile(r, "dirlink/f"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("directory symlink inside the root: %v", err)
	}
	if _, err := SubRoot(r, "dirlink"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("SubRoot on a symlink: %v", err)
	}
}

func TestSymlinkOutsideTheRootIsRefused(t *testing.T) {
	dir, r := newRoot(t)
	outside := filepath.Join(t.TempDir(), "x")
	write(t, outside, "x")
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenFile(r, "out"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("symlink out of the root: %v", err)
	}
}

func TestFIFOsDoNotBlock(t *testing.T) {
	dir, r := newRoot(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, func() {
		if _, _, err := OpenFile(r, "fifo"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("FIFO as a file: %v", err)
		}
		if _, err := SubRoot(r, "fifo"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("FIFO as a directory: %v", err)
		}
		if _, _, err := OpenFile(r, "fifo/x"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("FIFO on the way: %v", err)
		}
	})
}

func TestFileSwappedForAFIFOAfterTheLstat(t *testing.T) {
	dir, r := newRoot(t)
	p := filepath.Join(dir, "f")
	write(t, p, "x")
	testHookAfterLstat = func(string) {
		_ = os.Remove(p)
		_ = syscall.Mkfifo(p, 0o600)
	}
	defer func() { testHookAfterLstat = nil }()
	within(t, func() {
		if _, _, err := OpenFile(r, "f"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("swapped FIFO: %v", err)
		}
	})
}

func TestFileSwappedForALinkAfterTheLstat(t *testing.T) {
	dir, r := newRoot(t)
	p := filepath.Join(dir, "f")
	write(t, p, "x")
	write(t, filepath.Join(dir, "other"), "y")
	testHookAfterLstat = func(string) {
		_ = os.Remove(p)
		_ = os.Symlink("other", p)
	}
	defer func() { testHookAfterLstat = nil }()
	if _, _, err := OpenFile(r, "f"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("swapped in-root symlink: %v", err)
	}
}

func TestReadFileCap(t *testing.T) {
	dir, r := newRoot(t)
	write(t, filepath.Join(dir, "big"), strings.Repeat("a", 11))
	if _, err := ReadFile(r, "big", 10); !errors.Is(err, ErrUnsafe) {
		t.Errorf("over the cap: %v", err)
	}
	if b, err := ReadFile(r, "big", 11); err != nil || len(b) != 11 {
		t.Errorf("at the cap: %d %v", len(b), err)
	}
}

func TestBadElements(t *testing.T) {
	_, r := newRoot(t)
	for _, rel := range []string{"", ".", "../x"} {
		if _, _, err := OpenFile(r, rel); err == nil {
			t.Errorf("%q accepted", rel)
		}
	}
}
