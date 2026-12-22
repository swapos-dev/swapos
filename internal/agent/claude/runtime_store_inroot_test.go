package claude

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/safeopen"
)

// SWAPOS-83 P5: os.Root follows a symlink that stays inside the root even with
// O_NOFOLLOW. A link a job plants in its own config dir or in the store, pointing
// at another directory of the same tree, must be refused as well.
func TestEnsureLinksRefusesLinksInsideTheTree(t *testing.T) {
	slug := Slug("/srv/proj")
	cases := map[string]func(t *testing.T, cfg, store string){
		"config projects links to another config dir": func(t *testing.T, cfg, store string) {
			mustMkdirAll(t, filepath.Join(cfg, "elsewhere"))
			mustSymlink(t, "elsewhere", filepath.Join(cfg, "projects"))
		},
		"config file-history links to another config dir": func(t *testing.T, cfg, store string) {
			mustMkdirAll(t, filepath.Join(cfg, "elsewhere"))
			mustSymlink(t, "elsewhere", filepath.Join(cfg, "file-history"))
		},
		"store slug dir links to another store dir": func(t *testing.T, cfg, store string) {
			mustMkdirAll(t, filepath.Join(store, "other"))
			mustSymlink(t, "other", filepath.Join(store, slug))
		},
		"store file-history links to another store dir": func(t *testing.T, cfg, store string) {
			mustMkdirAll(t, filepath.Join(store, "other"))
			mustSymlink(t, "other", filepath.Join(store, "file-history"))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			cfg, store := filepath.Join(base, "cfg"), filepath.Join(base, "store")
			mustMkdirAll(t, cfg)
			mustMkdirAll(t, store)
			setup(t, cfg, store)
			err := ensureLinks(cfg, store, "/srv/proj", "sess-1", noOwner)
			if !errors.Is(err, ErrUnsafeStore) {
				t.Fatalf("err = %v, want ErrUnsafeStore", err)
			}
		})
	}
}

// A directory swapped for a FIFO must fail at once, not block the caller.
func TestEnsureLinksFIFODoesNotBlock(t *testing.T) {
	base := t.TempDir()
	cfg, store := filepath.Join(base, "cfg"), filepath.Join(base, "store")
	mustMkdirAll(t, cfg)
	mustMkdirAll(t, store)
	if err := syscall.Mkfifo(filepath.Join(cfg, "projects"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- ensureLinks(cfg, store, "/srv/proj", "sess-1", noOwner) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO was accepted as a directory")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ensureLinks blocked on a FIFO")
	}
}

func TestOpenUntrustedInRefusesInRootLinks(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "job", "handoff"))
	if err := os.WriteFile(filepath.Join(root, "job", "handoff", "s.md"), []byte("brief"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other.md"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openUntrustedIn(root, "job/handoff/s.md")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// the final element a link to another file of the tree
	if err := os.Remove(filepath.Join(root, "job", "handoff", "s.md")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "../../other.md", filepath.Join(root, "job", "handoff", "s.md"))
	if _, err := openUntrustedIn(root, "job/handoff/s.md"); !errors.Is(err, safeopen.ErrUnsafe) {
		t.Errorf("file link inside the root: %v", err)
	}
	// a directory on the way is a link to another directory of the tree
	mustMkdirAll(t, filepath.Join(root, "real", "handoff"))
	if err := os.WriteFile(filepath.Join(root, "real", "handoff", "s.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "real", filepath.Join(root, "linked"))
	if _, err := openUntrustedIn(root, "linked/handoff/s.md"); !errors.Is(err, safeopen.ErrUnsafe) {
		t.Errorf("directory link inside the root: %v", err)
	}
}
