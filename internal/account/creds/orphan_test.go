package creds

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// SWAPOS-75 c: a run copy an earlier daemon left, owned by the job user, while the
// job's cgroup is still populated. Reconcile restarts that job and the pick before
// the restart prepares the account: Prepare must adopt the copy, not call it
// insecure.

// ownerRule decides on the owner of <run>/<account> and nothing else.
func TestOwnerRuleOrphanCopy(t *testing.T) {
	m, _, _, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	rr, err := os.OpenRoot(run)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	owner := realUID() // the owner of everything the test made
	old := euid
	defer func() { euid = old }()
	euid = func() int { return owner + 1 } // the daemon is somebody else

	if got := m.ownerRule(rr, "a"); got != noJob {
		t.Errorf("no OrphanUID: %d", got)
	}
	m.OrphanUID = &owner
	if got := m.ownerRule(rr, "a"); got != owner {
		t.Errorf("copy owned by OrphanUID: %d, want %d", got, owner)
	}
	other := owner + 7
	m.OrphanUID = &other
	if got := m.ownerRule(rr, "a"); got != noJob {
		t.Errorf("copy owned by someone else: %d", got)
	}
	neg := -1
	m.OrphanUID = &neg
	if got := m.ownerRule(rr, "a"); got != noJob {
		t.Errorf("OrphanUID -1: %d", got)
	}
	m.OrphanUID = &owner
	if got := m.ownerRule(rr, "missing"); got != noJob {
		t.Errorf("missing copy: %d", got)
	}
	mustSymlink(t, filepath.Join(run, "a"), filepath.Join(run, "link"))
	if got := m.ownerRule(rr, "link"); got != noJob {
		t.Errorf("a link is never adopted: %d", got)
	}
	// a copy a job of this process holds keeps its own rule
	euid = old
	m2, _, _, _ := newMat(t)
	if _, rel, err := m2.Acquire(ctx, "a", realUID()); err != nil {
		t.Fatal(err)
	} else {
		defer rel()
	}
	rr2, err := os.OpenRoot(m2.runDir())
	if err != nil {
		t.Fatal(err)
	}
	defer rr2.Close()
	m2.OrphanUID = &other
	if got := m2.ownerRule(rr2, "a"); got != realUID() {
		t.Errorf("acquired copy: %d, want %d", got, realUID())
	}
}

// The real thing, with a second uid for the job (needs root to create one).
func TestPrepareAdoptsAJobOwnedLeftoverCopy(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to hand a run copy to another uid")
	}
	const job = 12345
	m, _, root, run := newMat(t)
	// an earlier daemon: the job held the copy and was still running at its end
	dir, _, err := m.Acquire(ctx, "a", job)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, CredentialsFile), credV2, 0o600) // the job refreshed its token
	if err := os.Lchown(filepath.Join(dir, CredentialsFile), job, -1); err != nil {
		t.Fatal(err)
	}

	// the new daemon: no lease in memory
	fresh := &Materializer{RunDir: run, Source: m.Source}
	if _, err := fresh.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Fatalf("without OrphanUID: %v, want ErrInsecure", err)
	}
	uid := job
	fresh = &Materializer{RunDir: run, Source: m.Source, OrphanUID: &uid}
	got, err := fresh.Prepare(ctx, "a")
	if err != nil {
		t.Fatalf("with OrphanUID: %v", err)
	}
	if got != filepath.Join(run, "a", "config") {
		t.Errorf("dir = %s", got)
	}
	// what the job refreshed went to the source, not lost
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("the job's refreshed token was not stored")
	}
	if b, err := fresh.ReadConfigFile("a", CredentialsFile); err != nil || string(b) != credV2 {
		t.Errorf("ReadConfigFile of the adopted copy: %q %v", b, err)
	}
	if fileUID(t, filepath.Join(run, "a", "config", CredentialsFile)) != job {
		t.Error("the file left the job's ownership")
	}

	// it is still untrusted input: a planted link is refused, however the owner matches
	p := filepath.Join(run, "a", "config", ProfileFile)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "/etc/hostname", p)
	if err := os.Lchown(p, job, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Errorf("symlinked profile in an adopted copy: %v, want ErrInsecure", err)
	}
	// and a file of a third uid is refused
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, p, profV1, 0o600)
	if err := os.Lchown(p, 54321, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Errorf("file of a third uid in an adopted copy: %v, want ErrInsecure", err)
	}
}
