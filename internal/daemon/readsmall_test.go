package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/safeopen"
)

// SWAPOS-83 P5: readSmall reads job-written files (.git, commondir) through
// safeopen: no link (also not one inside the directory), no wait on a FIFO, and a
// file over the cap is an error, not a truncation.
func TestReadSmallUntrustedFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if b, err := readSmall(write("ok", "gitdir: x")); err != nil || string(b) != "gitdir: x" {
		t.Fatalf("regular file: %q, %v", b, err)
	}
	if _, err := readSmall(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v (callers rely on ErrNotExist)", err)
	}
	if _, err := readSmall(write("big", strings.Repeat("a", maxGitFile+1))); !errors.Is(err, safeopen.ErrUnsafe) {
		t.Errorf("over the cap: %v", err)
	}
	if b, err := readSmall(write("edge", strings.Repeat("a", maxGitFile))); err != nil || len(b) != maxGitFile {
		t.Errorf("at the cap: %d, %v", len(b), err)
	}
	if err := os.Symlink("ok", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmall(filepath.Join(dir, "link")); !errors.Is(err, safeopen.ErrUnsafe) {
		t.Errorf("symlink to a file in the same directory: %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readSmall(fifo); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, safeopen.ErrUnsafe) {
			t.Errorf("FIFO: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readSmall blocked on a FIFO")
	}
}
