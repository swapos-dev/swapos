package claude

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// outsideDir returns a directory with one file; the test checks it stays the
// only entry and keeps its mode.
func outsideDir(t *testing.T) (dir string, check func()) {
	t.Helper()
	dir = t.TempDir()
	p := filepath.Join(dir, "secret")
	if err := os.WriteFile(p, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, func() {
		t.Helper()
		ents, _ := os.ReadDir(dir)
		fi, err := os.Stat(p)
		if len(ents) != 1 || err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("something outside the tree changed: %d entries, %v", len(ents), err)
		}
		if di, _ := os.Stat(dir); di.Mode().Perm() != 0o755 {
			t.Errorf("outside dir mode %04o", di.Mode().Perm())
		}
	}
}

func TestEnsureLinksNeverLeavesTheTrees(t *testing.T) {
	slug := Slug("/srv/proj")
	cases := map[string]func(t *testing.T, cfg, store, out string){
		"store slug dir is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, store)
			mustSymlink(t, out, filepath.Join(store, slug))
		},
		"store file-history is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, store)
			mustSymlink(t, out, filepath.Join(store, "file-history"))
		},
		"store session dir is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, filepath.Join(store, "file-history"))
			mustSymlink(t, out, filepath.Join(store, "file-history", "sess-1"))
		},
		"config projects is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, cfg)
			mustSymlink(t, out, filepath.Join(cfg, "projects"))
		},
		"config file-history is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, cfg)
			mustSymlink(t, out, filepath.Join(cfg, "file-history"))
		},
		"store itself is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, filepath.Dir(store))
			mustSymlink(t, out, store)
		},
		"config dir itself is a symlink": func(t *testing.T, cfg, store, out string) {
			mustMkdirAll(t, filepath.Dir(cfg))
			mustSymlink(t, out, cfg)
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			out, check := outsideDir(t)
			cfg, store := filepath.Join(root, "acct", "config"), filepath.Join(root, "store")
			plant(t, cfg, store, out)
			// owner = our own uid: the strict (job user) rules without needing root
			err := ensureLinks(cfg, store, "/srv/proj", "sess-1", os.Getuid())
			if !errors.Is(err, ErrUnsafeStore) && !errors.Is(err, syscall.ENOENT) {
				// planted links must be refused; "config missing" is the other safe outcome
				t.Fatalf("err = %v", err)
			}
			check()
		})
	}
}

func TestEnsureLinksWithOwnerHappyPathAndReplace(t *testing.T) {
	root := t.TempDir()
	cfg, store := filepath.Join(root, "acct", "config"), filepath.Join(root, "store")
	mustMkdirAll(t, cfg)
	uid := os.Getuid()
	if err := ensureLinks(cfg, store, "/srv/proj", "sess-1", uid); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(cfg, "projects", Slug("/srv/proj"))
	if got, _ := os.Readlink(link); got != filepath.Join(store, Slug("/srv/proj")) {
		t.Errorf("link -> %q", got)
	}
	// a wrong link is replaced, a real directory is refused
	_ = os.Remove(link)
	mustSymlink(t, "/nowhere", link)
	if err := ensureLinks(cfg, store, "/srv/proj", "sess-1", uid); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(link); got != filepath.Join(store, Slug("/srv/proj")) {
		t.Errorf("wrong link kept: %q", got)
	}
	_ = os.Remove(link)
	mustMkdirAll(t, link)
	if err := ensureLinks(cfg, store, "/srv/proj", "sess-1", uid); !errors.Is(err, ErrNotSymlink) {
		t.Errorf("real dir over the link: %v", err)
	}
	// a missing config dir is an error with a job user (Acquire makes it)
	if err := ensureLinks(filepath.Join(root, "none"), store, "/srv/proj", "sess-2", uid); err == nil {
		t.Error("config dir was created in a job-owned tree")
	}
	if os.Geteuid() == 0 {
		_ = os.Remove(link)
		if err := ensureLinks(cfg, store, "/srv/proj", "sess-3", 12345); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{store, filepath.Join(store, "file-history", "sess-3"), filepath.Join(cfg, "file-history")} { // the link names stay root's
			fi, err := os.Lstat(p)
			if err != nil || int(fi.Sys().(*syscall.Stat_t).Uid) != 12345 {
				t.Errorf("%s not owned by the job uid (%v)", p, err)
			}
		}
	}
}

// The runtime works on the root it was given and never reopens the config dir by
// path: a path swapped for a symlink after the open changes nothing outside.
func TestEnsureLinksRootIgnoresPathSwap(t *testing.T) {
	root := t.TempDir()
	out, check := outsideDir(t)
	cfg, store := filepath.Join(root, "acct", "config"), filepath.Join(root, "store")
	mustMkdirAll(t, cfg)
	cr, err := os.OpenRoot(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cr.Close()
	if err := os.Rename(cfg, cfg+".real"); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, out, cfg)
	if err := ensureLinksRoot(cr, store, "/srv/proj", "sess-1", os.Getuid()); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := os.Lstat(filepath.Join(cfg+".real", "projects", Slug("/srv/proj"))); err != nil {
		t.Errorf("link not made in the opened dir: %v", err)
	}
}

func TestLockDirRules(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	mustMkdirAll(t, store)
	for name, dir := range map[string]string{
		"the store":        store,
		"inside the store": filepath.Join(store, "locks"),
		"deep inside":      filepath.Join(store, "a", "b"),
	} {
		if err := checkLockDir(dir, store); !errors.Is(err, ErrUnsafeStore) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a symlink into the store does not hide it
	mustSymlink(t, store, filepath.Join(root, "alias"))
	if err := checkLockDir(filepath.Join(root, "alias", "locks"), store); !errors.Is(err, ErrUnsafeStore) {
		t.Errorf("alias: %v", err)
	}
	if err := checkLockDir(filepath.Join(root, "state", "locks"), store); err != nil {
		t.Errorf("outside: %v", err)
	}
	// store prefix with a longer name is not inside
	if err := checkLockDir(store+"-locks", store); err != nil {
		t.Errorf("sibling: %v", err)
	}
	// mode and owner of an existing lock dir
	loose := filepath.Join(root, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireFileLock(loose, "s1"); !errors.Is(err, ErrUnsafeStore) {
		t.Errorf("0755 lock dir: %v", err)
	}
	if fi, _ := os.Stat(loose); fi.Mode().Perm() != 0o755 {
		t.Error("the lock dir was changed instead of refused")
	}
}

func TestSessionLockSafety(t *testing.T) {
	t.Run("planted symlink as lock file", func(t *testing.T) {
		root := t.TempDir()
		out, check := outsideDir(t)
		locks := filepath.Join(root, "locks")
		mustMkdirAll(t, locks)
		mustSymlink(t, filepath.Join(out, "new"), filepath.Join(locks, "sess-1.lock"))
		if _, err := acquireFileLock(locks, "sess-1"); !errors.Is(err, ErrUnsafeStore) {
			t.Fatalf("err = %v", err)
		}
		check()
	})
	t.Run("lock dir is a symlink", func(t *testing.T) {
		root := t.TempDir()
		out, check := outsideDir(t)
		locks := filepath.Join(root, "locks")
		mustSymlink(t, out, locks)
		if _, err := acquireFileLock(locks, "sess-1"); !errors.Is(err, ErrUnsafeStore) {
			t.Fatalf("err = %v", err)
		}
		check()
	})
	t.Run("lock file is a directory", func(t *testing.T) {
		locks := filepath.Join(t.TempDir(), "locks")
		mustMkdirAll(t, filepath.Join(locks, "sess-1.lock"))
		if _, err := acquireFileLock(locks, "sess-1"); err == nil {
			t.Fatal("a directory was taken as a lock file")
		}
	})
	t.Run("busy and bad id", func(t *testing.T) {
		locks := filepath.Join(t.TempDir(), "locks")
		l, err := acquireFileLock(locks, "sess-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acquireFileLock(locks, "sess-1"); !errors.Is(err, ErrBusy) {
			t.Errorf("second lock: %v", err)
		}
		l.release()
		if l2, err := acquireFileLock(locks, "sess-1"); err != nil {
			t.Errorf("after release: %v", err)
		} else {
			l2.release()
		}
		if _, err := acquireFileLock(locks, "../x"); err == nil {
			t.Error("bad session id accepted")
		}
	})
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
