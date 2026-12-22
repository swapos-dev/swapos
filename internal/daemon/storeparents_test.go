package daemon

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// SWAPOS-83 P4: the session store is job-owned by design, so what is above it must
// not be writable by the job user, nor by group or others.
func TestCheckStoreParents(t *testing.T) {
	base := t.TempDir()
	me, mygid := uint32(os.Getuid()), uint32(os.Getgid())
	chmod := func(p string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	parent := filepath.Join(base, "state")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(parent, "sessions")

	// a store that does not exist yet, below a closed parent
	if err := checkStoreParents(store, fakeUID, fakeGID); err != nil {
		t.Fatalf("closed parent: %v", err)
	}
	// the store itself may be anything: it is job-owned (ADR-0014)
	if err := os.Mkdir(store, 0o777); err != nil {
		t.Fatal(err)
	}
	chmod(store, 0o777)
	if err := checkStoreParents(store, fakeUID, fakeGID); err != nil {
		t.Fatalf("the store's own mode must not matter: %v", err)
	}

	// owned by the job user
	if err := checkStoreParents(store, me, fakeGID); err == nil || !strings.Contains(err.Error(), "writable by the job user") {
		t.Errorf("parent owned by the job uid: %v", err)
	}
	// group-writable, and the job user's group
	chmod(parent, 0o775)
	if err := checkStoreParents(store, fakeUID, mygid); err == nil {
		t.Error("parent writable by the job group was accepted")
	}
	// group-writable for another group, and other-writable: refused for anyone
	if err := checkStoreParents(store, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "group or others") {
		t.Errorf("group-writable parent: %v", err)
	}
	chmod(parent, 0o757)
	if err := checkStoreParents(store, fakeUID, fakeGID); err == nil {
		t.Error("other-writable parent was accepted")
	}
	// a writable directory further up counts as well, also when the store is missing
	chmod(parent, 0o755)
	chmod(base, 0o777)
	missing := filepath.Join(parent, "deeper", "sessions")
	if err := checkStoreParents(missing, fakeUID, fakeGID); err == nil {
		t.Error("a group/other-writable ancestor of a missing store was accepted")
	}
	chmod(base, 0o755)
	if err := checkStoreParents(missing, fakeUID, fakeGID); err != nil {
		t.Errorf("closed ancestors: %v", err)
	}
	// a sticky directory (like /tmp) higher up does not count
	chmod(base, 0o777|os.ModeSticky)
	if err := checkStoreParents(store, fakeUID, fakeGID); err != nil {
		t.Errorf("sticky ancestor: %v", err)
	}
	chmod(base, 0o755)
	// ... but the store's own parent may not be sticky and world-writable: the store
	// is handed to the job user, whose owner may rename it even there (SWAPOS-83 L5,
	// N5), whether the store exists yet or not
	chmod(parent, 0o777|os.ModeSticky)
	for _, s := range []string{store, filepath.Join(parent, "not-yet")} {
		if err := checkStoreParents(s, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "sticky") {
			t.Errorf("%s in a sticky world-writable directory: %v", s, err)
		}
	}
	// sticky, not world-writable, and not the job user's: nothing to refuse
	chmod(parent, 0o775|os.ModeSticky)
	if err := checkStickyParent(store, fakeUID, fakeGID); err != nil {
		t.Errorf("sticky parent the job cannot write: %v", err)
	}
	// F3: ... but one the job user can write is refused: group-writable for its
	// group, or owned by it
	if err := checkStickyParent(store, fakeUID, mygid); err == nil {
		t.Error("sticky parent group-writable for the job's group was accepted")
	}
	chmod(parent, 0o755|os.ModeSticky)
	if err := checkStickyParent(store, fakeUID, mygid); err != nil {
		t.Errorf("sticky parent, not group-writable: %v", err)
	}
	if err := checkStickyParent(store, me, fakeGID); err == nil {
		t.Error("sticky parent owned by the job user was accepted")
	}
	chmod(parent, 0o755)

	// a symlink in the way is checked through its target
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	chmod(open, 0o777)
	link := filepath.Join(base, "link")
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	if err := checkStoreParents(filepath.Join(link, "sessions"), fakeUID, fakeGID); err == nil {
		t.Error("a store behind a link to a writable directory was accepted")
	}
	if err := checkStoreParents("relative/sessions", fakeUID, fakeGID); err == nil {
		t.Error("a relative path was accepted")
	}
}

// The check runs when job_user is set, before anything is created.
func TestPrepareJobIsolationRefusesAWritableStoreParent(t *testing.T) {
	asRoot(t, os.Getuid())
	stubHardlinks(t, nil)
	fakeUsers(t, user.User{Uid: "4242421", Gid: "4242422", Username: "swapos-job"})
	oldFile, oldOwner := jobUIDsFile, jobUIDsOwner
	t.Cleanup(func() { jobUIDsFile, jobUIDsOwner = oldFile, oldOwner })
	jobUIDsOwner = uint32(os.Getuid())
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"claude", "swapos"} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o777); err != nil {
		t.Fatal(err)
	}
	c := Defaults()
	c.JobUser = "swapos-job"
	c.ClaudeBinary, c.SwaposBinary = filepath.Join(bin, "claude"), filepath.Join(bin, "swapos")
	c.JobHomeRoot, c.JobStateDir = filepath.Join(base, "jobs", "home"), filepath.Join(base, "jobs", "state")
	c.SessionStore = filepath.Join(state, "sessions")
	useJobUIDsFile(t, "4242421\n", 0o644)
	if _, err := c.prepareJobIsolation(); err == nil || !strings.Contains(err.Error(), "session_store") {
		t.Fatalf("err = %v, want a session_store refusal", err)
	}
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}
	// the job-home registry is made like the other job roots and handed to JobDirs
	c.JobHomeRegistry = filepath.Join(base, "run", "job-home")
	iso, err := c.prepareJobIsolation()
	if err != nil {
		t.Fatalf("closed parent: %v", err)
	}
	if iso.Dirs.Registry != c.JobHomeRegistry {
		t.Errorf("registry = %q", iso.Dirs.Registry)
	}
	if fi, err := os.Stat(c.JobHomeRegistry); err != nil || fi.Mode().Perm() != 0o711 {
		t.Errorf("registry dir: %v %v", fi, err)
	}
}
