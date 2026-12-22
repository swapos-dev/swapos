package claude

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// SWAPOS-75 a: the daemon records each job's HOME where its policy hook can read it
// without trusting the job's environment.
func TestJobDirsRecordTheHomeInTheRegistry(t *testing.T) {
	d := newDirs(t)
	d.Registry = filepath.Join(t.TempDir(), "job-home")
	if err := os.Mkdir(d.Registry, 0o711); err != nil {
		t.Fatal(err)
	}
	home, _, err := d.Ensure("job-1")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(d.Registry, "job-1")
	b, err := os.ReadFile(p)
	if err != nil || strings.TrimSpace(string(b)) != home {
		t.Fatalf("record = %q, %v; want %q", b, err, home)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Errorf("record mode %04o, want 0644", fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(d.Registry); len(ents) != 1 {
		t.Errorf("temp files left behind: %v", ents)
	}
	// idempotent, and a record that was changed is rewritten
	if err := os.WriteFile(p, []byte("/elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Ensure("job-1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); strings.TrimSpace(string(b)) != home {
		t.Errorf("record not rewritten: %q", b)
	}
	// a symlink planted at the temp name is not followed
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(d.Registry, ".tmp-job-2")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Ensure("job-2"); err == nil {
		t.Error("a symlink at the temp name was followed")
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("file outside the registry was written: %q", b)
	}
	_ = os.Remove(filepath.Join(d.Registry, ".tmp-job-2"))

	// the sweeper finds a record whose job is gone, and Remove deletes it
	if err := os.WriteFile(filepath.Join(d.Registry, "job-gone"), []byte("/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ids, err := d.IDs()
	if err != nil || !slices.Contains(ids, "job-gone") {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
	removed, err := d.Sweep(func(id string) bool { return id == "job-1" })
	if err != nil || !slices.Contains(removed, "job-gone") {
		t.Fatalf("Sweep = %v, %v", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(d.Registry, "job-gone")); !os.IsNotExist(err) {
		t.Error("stale record kept")
	}
	if err := d.Remove("job-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Error("record kept after Remove")
	}
}

// SWAPOS-83 L3: a root written with a trailing slash still gives a clean HOME, so
// the policy hook (which accepts only clean paths) does not drop the record.
func TestJobDirsHomeIsCleanWhateverTheRoot(t *testing.T) {
	d := newDirs(t)
	d.HomeRoot += "/"
	d.StateRoot += "//"
	d.Registry = filepath.Join(t.TempDir(), "job-home")
	if err := os.Mkdir(d.Registry, 0o711); err != nil {
		t.Fatal(err)
	}
	home, state, err := d.Ensure("job-1")
	if err != nil {
		t.Fatal(err)
	}
	if home != filepath.Clean(home) || state != filepath.Clean(state) {
		t.Fatalf("paths not clean: %q %q", home, state)
	}
	b, err := os.ReadFile(filepath.Join(d.Registry, "job-1"))
	if err != nil || strings.TrimSpace(string(b)) != filepath.Clean(strings.TrimSpace(string(b))) {
		t.Fatalf("record %q is not clean: %v", b, err)
	}
}

// SWAPOS-83 L6: Sweep removes the temp files a cut-short register left behind, only
// regular files, and not while the job is kept.
func TestSweepRemovesStaleRegistryTempFiles(t *testing.T) {
	d := newDirs(t)
	d.Registry = filepath.Join(t.TempDir(), "job-home")
	if err := os.Mkdir(d.Registry, 0o711); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d.Registry, name), []byte("/x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".tmp-job-stale")
	write(".tmp-job-kept")
	write(".tmp-")            // no id
	write(".other-job-stale") // not ours
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(d.Registry, ".tmp-job-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d.Registry, ".tmp-job-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Sweep(func(id string) bool { return id == "job-kept" }); err != nil {
		t.Fatal(err)
	}
	gone := func(name string) bool {
		_, err := os.Lstat(filepath.Join(d.Registry, name))
		return os.IsNotExist(err)
	}
	if !gone(".tmp-job-stale") {
		t.Error("a stale temp file was kept")
	}
	for _, n := range []string{".tmp-job-kept", ".tmp-", ".other-job-stale", ".tmp-job-link", ".tmp-job-dir"} {
		if gone(n) {
			t.Errorf("%s was removed", n)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("the link was followed: %q", b)
	}
}

func TestJobDirsWithoutRegistryWriteNothing(t *testing.T) {
	d := newDirs(t)
	if _, _, err := d.Ensure("job-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("job-1"); err != nil {
		t.Fatal(err)
	}
}
