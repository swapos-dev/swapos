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
	cfg := filepath.Join(root, "cfg")
	if err := ensureLinks(cfg, store, "/srv/proj", "sess-1"); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireFileLock(store, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()

	for _, d := range []string{
		store,
		filepath.Join(store, Slug("/srv/proj")),
		filepath.Join(store, "file-history"),
		filepath.Join(store, "file-history", "sess-1"),
		filepath.Join(store, "locks"),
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
}
