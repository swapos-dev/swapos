package daemon

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func asRoot(t *testing.T, euid int) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return euid }
	t.Cleanup(func() { geteuid = old })
}

func fakeUsers(t *testing.T, users ...user.User) {
	t.Helper()
	oldN, oldI := lookupUser, lookupUID
	find := func(match func(user.User) bool) (*user.User, error) {
		for _, u := range users {
			if match(u) {
				return &u, nil
			}
		}
		return nil, user.UnknownUserError("x")
	}
	lookupUser = func(n string) (*user.User, error) { return find(func(u user.User) bool { return u.Username == n }) }
	lookupUID = func(id string) (*user.User, error) { return find(func(u user.User) bool { return u.Uid == id }) }
	t.Cleanup(func() { lookupUser, lookupUID = oldN, oldI })
}

func TestJobUserConfigValidation(t *testing.T) {
	cfg := func(mut func(*Config)) error {
		c := Defaults()
		c.StateDir, c.Socket, c.SessionStore, c.LogsDir = "/s", "/s/sock", "/s/sessions", "/s/logs"
		c.SwaposBinary = "swapos"
		mut(&c)
		return c.Validate()
	}
	asRoot(t, 0)
	if err := cfg(func(c *Config) {}); err != nil {
		t.Fatalf("job_user unset must validate: %v", err)
	}
	for _, ok := range []string{"swapos-job", "_svc", "1001", "swapos.job"} {
		if err := cfg(func(c *Config) { c.JobUser = ok }); err != nil {
			t.Errorf("job_user %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"-x", "a b", "a/b", "x;y", "1e3x$", "99999999999"} {
		if err := cfg(func(c *Config) { c.JobUser = bad }); err == nil {
			t.Errorf("job_user %q must be rejected", bad)
		}
	}
	if err := cfg(func(c *Config) { c.JobUser, c.JobHomeRoot = "swapos-job", "relative/home" }); err == nil ||
		!strings.Contains(err.Error(), "job_home_root must be an absolute path") {
		t.Errorf("relative job_home_root: %v", err)
	}
	if err := cfg(func(c *Config) { c.JobUser, c.JobStateDir = "swapos-job", c.JobHomeRoot }); err == nil ||
		!strings.Contains(err.Error(), "different directories") {
		t.Errorf("same roots: %v", err)
	}
}

func TestJobUserWhileNotRootIsAConfigError(t *testing.T) {
	asRoot(t, 1000)
	c := Defaults()
	c.StateDir, c.Socket, c.SessionStore, c.LogsDir, c.SwaposBinary = "/s", "/s/sock", "/s/sessions", "/s/logs", "swapos"
	c.JobUser = "swapos-job"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "job_user is set but swaposd runs as uid 1000") {
		t.Fatalf("err = %v", err)
	}
	c.JobUser = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("a non-root daemon without job_user is fine: %v", err)
	}
}

func TestJobUserYAMLKeys(t *testing.T) {
	asRoot(t, 0)
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte("job_user: swapos-job\njob_home_root: /h\njob_state_dir: /st\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if c.JobUser != "swapos-job" || c.JobHomeRoot != "/h" || c.JobStateDir != "/st" {
		t.Fatalf("%+v", c)
	}
	d, _ := Load(filepath.Join(t.TempDir(), "none.yaml"), false)
	if d.JobHomeRoot != DefaultJobHomeRoot || d.JobStateDir != DefaultJobStateDir || d.JobUser != "" {
		t.Fatalf("defaults: %q %q %q", d.JobUser, d.JobHomeRoot, d.JobStateDir)
	}
}

func TestResolveJobUser(t *testing.T) {
	fakeUsers(t,
		user.User{Uid: "0", Gid: "0", Username: "root"},
		user.User{Uid: "1001", Gid: "1002", Username: "swapos-job"},
		user.User{Uid: "1003", Gid: "0", Username: "rootgroup"},
	)
	c := &Config{}
	if u, err := c.ResolveJobUser(); u != nil || err != nil {
		t.Fatalf("unset: %v %v", u, err)
	}
	for _, name := range []string{"swapos-job", "1001"} {
		c.JobUser = name
		u, err := c.ResolveJobUser()
		if err != nil || u.UID != 1001 || u.GID != 1002 || u.Name != "swapos-job" {
			t.Fatalf("%s: %+v %v", name, u, err)
		}
	}
	for _, name := range []string{"root", "0", "rootgroup", "missing", "4242"} {
		c.JobUser = name
		if u, err := c.ResolveJobUser(); err == nil {
			t.Errorf("job_user %q must be refused, got %+v", name, u)
		}
	}
}

func TestJobUserPureGoLookupOfRoot(t *testing.T) {
	// The real passwd path (no fakes): root exists on any Linux, and is refused.
	c := &Config{JobUser: "root"}
	if _, err := c.ResolveJobUser(); err == nil || !strings.Contains(err.Error(), "must not be root") {
		t.Fatalf("err = %v", err)
	}
}

// --- writable-binary refusal -------------------------------------------------

const fakeUID, fakeGID = 4242421, 4242422

func TestCheckNotJobWritable(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	me, mygid := uint32(os.Getuid()), uint32(os.Getgid())
	chmod := func(p string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}

	if err := checkNotJobWritable(bin, fakeUID, fakeGID); err != nil {
		t.Fatalf("a binary and parents the job cannot write must pass: %v", err)
	}
	if err := checkNotJobWritable(bin, me, fakeGID); err == nil || !strings.Contains(err.Error(), "writable by the job user") {
		t.Fatalf("a binary owned by the job uid must be refused: %v", err)
	}
	chmod(bin, 0o775)
	if err := checkNotJobWritable(bin, fakeUID, mygid); err == nil {
		t.Error("group-writable with the job gid must be refused")
	}
	if err := checkNotJobWritable(bin, fakeUID, fakeGID); err != nil {
		t.Errorf("group-writable for a different group is fine: %v", err)
	}
	chmod(bin, 0o757)
	if err := checkNotJobWritable(bin, fakeUID, fakeGID); err == nil {
		t.Error("world-writable must be refused")
	}
	chmod(bin, 0o755)

	chmod(dir, 0o777) // parent directory: the job could rename the binary away
	if err := checkNotJobWritable(bin, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("world-writable parent must be refused, naming it: %v", err)
	}
	chmod(dir, os.ModeSticky|0o777) // sticky: others cannot replace our entries
	if err := checkNotJobWritable(bin, fakeUID, fakeGID); err != nil {
		t.Errorf("sticky parent must not count: %v", err)
	}
	chmod(dir, 0o755)

	// A symlink whose target dir is writable is refused too (checked resolved).
	wdir := filepath.Join(t.TempDir(), "w")
	if err := os.Mkdir(wdir, 0o777); err != nil {
		t.Fatal(err)
	}
	chmod(wdir, 0o777)
	real := filepath.Join(wdir, "claude")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := checkNotJobWritable(link, fakeUID, fakeGID); err == nil {
		t.Error("a symlink to a binary in a writable directory must be refused")
	}
	if err := checkNotJobWritable("relative/claude", fakeUID, fakeGID); err == nil {
		t.Error("relative path must be refused")
	}
}

func TestEnsureJobRoot(t *testing.T) {
	me := uint32(os.Getuid())
	p := filepath.Join(t.TempDir(), "swapos-job", "home")
	if err := ensureJobRoot(p, me, fakeUID, fakeGID); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{p, filepath.Dir(p)} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o711 {
			t.Fatalf("%s: %v %v, want 0711", d, fi, err)
		}
	}
	if err := ensureJobRoot(p, me, fakeUID, fakeGID); err != nil {
		t.Fatalf("existing root: %v", err)
	}
	if err := os.Chmod(p, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := ensureJobRoot(p, me, fakeUID, fakeGID); err == nil {
		t.Error("a group/world-writable root must be refused")
	}
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ensureJobRoot(p, me, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "searchable") {
		t.Errorf("a root the job cannot traverse must be refused: %v", err)
	}
	if err := os.Chmod(p, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := ensureJobRoot(p, me+1, fakeUID, fakeGID); err == nil {
		t.Error("a root owned by someone else must be refused")
	}
}

func TestEnsureJobRootRefusesSymlinkAndWritableAncestor(t *testing.T) {
	me := uint32(os.Getuid())
	base := t.TempDir()

	// The root itself is a symlink (planted or not): refused, nothing followed.
	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "home")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureJobRoot(link, me, fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked root: %v", err)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o700 {
		t.Fatalf("the symlink target was chmodded to %v", fi.Mode().Perm())
	}
	// A dangling symlink is a symlink too, and is not created through.
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := ensureJobRoot(dangling, me, fakeUID, fakeGID); err == nil {
		t.Fatal("dangling symlink root must be refused")
	}
	if _, err := os.Lstat(filepath.Join(base, "nowhere")); err == nil {
		t.Fatal("created a directory through a dangling symlink")
	}

	// A job-writable ancestor: refused before anything is created below it.
	wr := filepath.Join(base, "writable")
	if err := os.Mkdir(wr, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wr, 0o777); err != nil {
		t.Fatal(err)
	}
	err := ensureJobRoot(filepath.Join(wr, "job", "home"), me, fakeUID, fakeGID)
	if err == nil || !strings.Contains(err.Error(), "writable by the job user") {
		t.Fatalf("job-writable ancestor: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(wr, "job")); err == nil {
		t.Fatal("a directory was created below a job-writable ancestor")
	}
	// ... and an ancestor owned by the job uid.
	if err := ensureJobRoot(filepath.Join(base, "x", "y"), me, me, fakeGID); err == nil {
		t.Fatal("an ancestor owned by the job uid must be refused")
	}
}

func useJobUIDsFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "job-uids")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	oldF, oldO := jobUIDsFile, jobUIDsOwner
	jobUIDsFile, jobUIDsOwner = p, uint32(os.Getuid()) // tests are not root: "root-owned" = ours
	t.Cleanup(func() { jobUIDsFile, jobUIDsOwner = oldF, oldO })
	return p
}

func TestCheckJobUIDsFile(t *testing.T) {
	useJobUIDsFile(t, "# job users\n65001\n"+"4242421 # swapos-job\n", 0o644)
	if err := checkJobUIDsFile(fakeUID, fakeGID); err != nil {
		t.Fatalf("listed uid: %v", err)
	}
	if err := checkJobUIDsFile(65001, fakeGID); err != nil {
		t.Fatalf("first listed uid: %v", err)
	}
	if err := checkJobUIDsFile(4242, fakeGID); err == nil || !strings.Contains(err.Error(), "does not list the job uid 4242") {
		t.Fatalf("unlisted uid (a prefix of a listed one must not match): %v", err)
	}
	// A file the job user owns, or could write through its directory, is untrusted.
	if err := checkJobUIDsFile(uint32(os.Getuid()), fakeGID); err == nil {
		t.Fatal("a file owned by the job uid must be refused")
	}
}

func TestCheckJobUIDsFileRefusals(t *testing.T) {
	p := useJobUIDsFile(t, "4242421\n", 0o664)
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Fatalf("group-writable: %v", err)
	}
	if err := os.Chmod(p, 0o646); err != nil {
		t.Fatal(err)
	}
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil {
		t.Fatal("world-writable must be refused")
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	jobUIDsOwner = uint32(os.Getuid()) + 1
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "must be owned by") {
		t.Fatalf("wrong owner: %v", err)
	}
	jobUIDsOwner = uint32(os.Getuid())

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	jobUIDsFile = link
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
	jobUIDsFile = filepath.Join(t.TempDir(), "missing")
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil || !strings.Contains(err.Error(), "echo 4242421") {
		t.Fatalf("missing file must say how to create it: %v", err)
	}
	dir := t.TempDir()
	jobUIDsFile = dir
	if err := checkJobUIDsFile(fakeUID, fakeGID); err == nil {
		t.Fatal("a directory is not a uid list")
	}
}

func TestPrepareJobIsolationNeedsJobUIDsFile(t *testing.T) {
	asRoot(t, os.Getuid())
	stubHardlinks(t, nil)
	me := os.Getuid()
	fakeUsers(t, user.User{Uid: "4242421", Gid: "4242422", Username: "swapos-job"})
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
	c := Defaults()
	c.JobUser = "swapos-job"
	c.ClaudeBinary, c.SwaposBinary = filepath.Join(bin, "claude"), filepath.Join(bin, "swapos")
	c.JobHomeRoot, c.JobStateDir = filepath.Join(base, "jobs", "home"), filepath.Join(base, "jobs", "state")

	jobUIDsFile = filepath.Join(base, "none")
	t.Cleanup(func(f string, o uint32) func() { return func() { jobUIDsFile, jobUIDsOwner = f, o } }(jobUIDsFile, jobUIDsOwner))
	jobUIDsOwner = uint32(me)
	if _, err := c.prepareJobIsolation(); err == nil || !strings.Contains(err.Error(), "job-uids") && !strings.Contains(err.Error(), "none") {
		t.Fatalf("a missing uid list must stop the start: %v", err)
	}
	useJobUIDsFile(t, "4242421\n", 0o644)
	iso, err := c.prepareJobIsolation()
	if err != nil {
		t.Fatal(err)
	}
	if iso.User.UID != 4242421 || iso.Dirs.HomeRoot != c.JobHomeRoot {
		t.Fatalf("%+v", iso)
	}
}
