package claude

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func newDirs(t *testing.T) *JobDirs {
	t.Helper()
	base := t.TempDir()
	d := &JobDirs{HomeRoot: filepath.Join(base, "home"), StateRoot: filepath.Join(base, "state"), UID: os.Getuid(), GID: os.Getgid()}
	for _, p := range []string{d.HomeRoot, d.StateRoot} {
		if err := os.Mkdir(p, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestJobDirsEnsureAndRemove(t *testing.T) {
	d := newDirs(t)
	home, state, err := d.Ensure("job-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{home, state} {
		fi, err := os.Stat(p)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Idempotent: a restarted job keeps its HOME.
	if _, _, err := d.Ensure("job-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "marker")); err != nil {
		t.Fatalf("Ensure must keep an existing HOME: %v", err)
	}
	if err := d.Remove("job-1"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{home, state} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still exists (%v)", p, err)
		}
	}
	if err := d.Remove("job-1"); err != nil {
		t.Fatalf("removing twice must not fail: %v", err)
	}
}

func TestJobDirsRejectBadIDs(t *testing.T) {
	d := newDirs(t)
	for _, id := range []string{"", "..", "../x", "a/b", ".hidden"} {
		if _, _, err := d.Ensure(id); err == nil {
			t.Errorf("Ensure(%q) must fail", id)
		}
		if err := d.Remove(id); err == nil {
			t.Errorf("Remove(%q) must fail", id)
		}
	}
}

// A job controls everything below its HOME: planted symlinks must be removed as
// links, never followed to the (root-owned) target they point at.
func TestJobDirsRemoveNeverFollowsSymlinks(t *testing.T) {
	d := newDirs(t)
	victim := t.TempDir()
	secret := filepath.Join(victim, "secret")
	if err := os.WriteFile(secret, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	home, _, err := d.Ensure("job-1")
	if err != nil {
		t.Fatal(err)
	}
	plant := func(name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	plant("dirlink", victim)
	plant("filelink", secret)
	plant("rel", "../../../../../../../../../../"+victim)
	if err := os.MkdirAll(filepath.Join(home, "sub", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(home, "sub", "deeper", "link")); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("job-1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "keep" {
		t.Fatalf("a symlink in the job HOME was followed: %v %q", err, b)
	}
	if _, err := os.Lstat(home); !os.IsNotExist(err) {
		t.Fatalf("HOME not removed: %v", err)
	}
}

// The job directory entry itself may have been swapped for a symlink.
func TestJobDirsRemoveWhenEntryIsSymlink(t *testing.T) {
	d := newDirs(t)
	victim := t.TempDir()
	secret := filepath.Join(victim, "secret")
	if err := os.WriteFile(secret, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(d.HomeRoot, "job-2")); err != nil {
		t.Fatal(err)
	}
	// Ensure replaces a non-directory entry and never chowns through the link.
	if _, _, err := d.Ensure("job-2"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(d.HomeRoot, "job-2")); err != nil || !fi.IsDir() {
		t.Fatalf("Ensure left %v %v, want a real directory", fi, err)
	}
	if err := os.RemoveAll(filepath.Join(d.HomeRoot, "job-2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(d.HomeRoot, "job-2")); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("job-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("removing a symlinked job dir deleted the target: %v", err)
	}
}

func TestJobDirsSweep(t *testing.T) {
	d := newDirs(t)
	for _, id := range []string{"live", "done", "orphan"} {
		if _, _, err := d.Ensure(id); err != nil {
			t.Fatal(err)
		}
	}
	// A stray name that is not a job id is left alone.
	if err := os.Mkdir(filepath.Join(d.HomeRoot, ".keep"), 0o700); err != nil {
		t.Fatal(err)
	}
	removed, err := d.Sweep(func(id string) bool { return id == "live" })
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(removed)
	if !slices.Equal(removed, []string{"done", "orphan"}) {
		t.Fatalf("removed = %v", removed)
	}
	ids, _ := d.IDs()
	if !slices.Equal(ids, []string{".keep", "live"}) {
		t.Fatalf("left = %v", ids)
	}
}
