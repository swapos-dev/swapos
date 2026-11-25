package claude

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestStoreDirsArePrivate(t *testing.T) {
	old := syscall.Umask(0) // prove the chmod, not the umask, sets the mode
	defer syscall.Umask(old)

	root := t.TempDir()
	store := filepath.Join(root, "store")
	locks := filepath.Join(root, "state", "locks")
	cfg := filepath.Join(root, "cfg")
	if err := ensureLinks(cfg, store, "/srv/proj", "sess-1", noOwner); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireFileLock(locks, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()

	for _, d := range []string{
		store,
		filepath.Join(store, Slug("/srv/proj")),
		filepath.Join(store, "file-history"),
		filepath.Join(store, "file-history", "sess-1"),
		locks,
		filepath.Join(cfg, "projects"),
		filepath.Join(cfg, "file-history"),
	} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != 0o700 {
			t.Errorf("%s mode = %04o, want 0700", d, got)
		}
	}
	if fi, err := os.Stat(filepath.Join(locks, "sess-1.lock")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("lock file: %v %v", fi, err)
	}
	// the store no longer holds the locks
	if _, err := os.Lstat(filepath.Join(store, "locks")); err == nil {
		t.Error("lock files in the job-writable store")
	}
}
