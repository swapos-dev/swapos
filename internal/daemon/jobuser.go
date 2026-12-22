package daemon

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/agent/claude"
)

// ensureLockDir makes <stateDir>/locks: owned by the daemon, mode exactly 0700,
// which is what the runtime requires of a lock dir (it refuses and never repairs
// one). It first checks that the state dir is the daemon's and that the job user
// cannot write it or any directory above it (MkdirAll does not tighten an
// existing directory), then works relative to a handle on the state dir: a
// symlink or foreign owner at `locks` is refused, nothing is chmodded by path.
func ensureLockDir(stateDir string, uid, gid uint32) error {
	if err := checkNotJobWritable(stateDir, uid, gid); err != nil {
		return fmt.Errorf("state_dir: %w", err)
	}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return err
	}
	defer root.Close()
	self, err := root.Lstat(".")
	if err != nil {
		return err
	}
	if st, ok := self.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(geteuid()) {
		return fmt.Errorf("state_dir %s must be owned by the daemon's uid %d", stateDir, geteuid())
	}
	const name = "locks"
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s/%s: %w", stateDir, name, err)
	}
	fi, err := root.Lstat(name)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s/%s is a symlink", stateDir, name)
	case !fi.IsDir():
		return fmt.Errorf("%s/%s is not a directory", stateDir, name)
	case !ok || st.Uid != uint32(geteuid()):
		return fmt.Errorf("%s/%s must be owned by the daemon's uid %d", stateDir, name, geteuid())
	}
	if fi.Mode().Perm() != 0o700 {
		if err := root.Chmod(name, 0o700); err != nil {
			return fmt.Errorf("chmod %s/%s: %w", stateDir, name, err)
		}
	}
	return nil
}

// Defaults of the per-job directory roots (ADR-0014 §2). They are NOT below
// state_dir: the job user must be able to walk to its HOME, and state_dir is
// 0700. Each root is root-owned 0711; only <root>/<job-id> belongs to the job.
const (
	DefaultJobHomeRoot = "/var/lib/swapos-job/home"
	DefaultJobStateDir = "/var/lib/swapos-job/state"
)

// NoIsolationWarning is logged once at start when jobs run as the daemon's uid.
const NoIsolationWarning = "jobs share the daemon uid: no isolation"

var (
	jobUserNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
	jobUserUIDRe  = regexp.MustCompile(`^[0-9]{1,10}$`)

	// Indirections for tests.
	checkHardlinks = creds.CheckProtectedHardlinks
	geteuid        = os.Geteuid
	lookupUser     = user.Lookup
	lookupUID      = user.LookupId
)

// checkJobUser is the config-only part of job_user validation (no passwd lookup).
func (c *Config) checkJobUser() error {
	if c.JobUser == "" {
		return nil
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf("config: "+format, a...)) }
	if !jobUserNameRe.MatchString(c.JobUser) && !jobUserUIDRe.MatchString(c.JobUser) {
		bad("job_user %q must be a user name or a numeric uid", c.JobUser)
	}
	if uid := geteuid(); uid != 0 {
		bad("job_user is set but swaposd runs as uid %d: switching users needs root. "+
			"Remove job_user to run jobs as the daemon's own uid, or run swaposd as root", uid)
	}
	if c.JobHomeRoot == "" || c.JobStateDir == "" {
		bad("job_home_root and job_state_dir must not be empty when job_user is set")
	} else if filepath.Clean(c.JobHomeRoot) == filepath.Clean(c.JobStateDir) {
		bad("job_home_root and job_state_dir must be different directories")
	}
	return errors.Join(errs...)
}

// ResolveJobUser looks job_user up in the passwd database (pure Go with
// CGO_ENABLED=0: /etc/passwd). It returns nil when job_user is unset. The job
// user must not be root and must not have root as its primary group.
func (c *Config) ResolveJobUser() (*claude.JobUser, error) {
	if c.JobUser == "" {
		return nil, nil
	}
	var (
		u   *user.User
		err error
	)
	if jobUserUIDRe.MatchString(c.JobUser) {
		u, err = lookupUID(c.JobUser)
	} else {
		u, err = lookupUser(c.JobUser)
	}
	if err != nil {
		return nil, fmt.Errorf("config: job_user %q: %w (create the user, e.g. `useradd --system swapos-job`)", c.JobUser, err)
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("config: job_user %q has a non-numeric uid/gid in passwd: %w", c.JobUser, err)
	}
	if uid == 0 || gid == 0 {
		return nil, fmt.Errorf("config: job_user %q is uid %d / gid %d: the job user must not be root or in group root", c.JobUser, uid, gid)
	}
	return &claude.JobUser{Name: u.Username, UID: uint32(uid), GID: uint32(gid)}, nil
}

// jobIsolation is everything the daemon prepares when job_user is set.
type jobIsolation struct {
	User   *claude.JobUser
	Dirs   *claude.JobDirs
	Claude string // absolute path of the agent binary
	Swapos string // absolute path of the swapos binary (the __exec helper)
	// ClaudeMissing is set when claude_binary was not found at start; jobs are
	// then refused until it is installed and swaposd restarted.
	ClaudeMissing string
}

// prepareJobIsolation resolves the job user and the binaries, refuses a binary
// (or any directory above it) that the job user could modify, and creates the
// per-job directory roots. It returns nil when job_user is unset.
func (c *Config) prepareJobIsolation() (*jobIsolation, error) {
	u, err := c.ResolveJobUser()
	if err != nil || u == nil {
		return nil, err
	}
	// Without protected_hardlinks a job could hard-link a root-owned file (a
	// credential, a binary) into a directory it owns and have it handed back.
	if err := checkHardlinks(); err != nil {
		return nil, fmt.Errorf("config: job_user needs fs.protected_hardlinks=1 on this host: %w", err)
	}
	iso := &jobIsolation{User: u}
	if iso.Claude, err = absBinary("claude_binary", c.ClaudeBinary); err != nil {
		// Not installed (yet): the daemon still serves, and every job is refused
		// until the binary is installed and swaposd restarted, so an unchecked
		// binary never runs as the job user.
		if !errors.Is(err, exec.ErrNotFound) {
			return nil, err
		}
		iso.Claude, iso.ClaudeMissing = "", err.Error()
	}
	if iso.Swapos, err = absBinary("swapos_binary", c.SwaposBinary); err != nil {
		return nil, err
	}
	for _, b := range []struct{ name, path string }{{"claude_binary", iso.Claude}, {"swapos_binary", iso.Swapos}} {
		if b.path == "" {
			continue
		}
		if err := checkNotJobWritable(b.path, u.UID, u.GID); err != nil {
			return nil, fmt.Errorf("%s: %w", b.name, err)
		}
	}
	roots := []struct{ name, path string }{{"job_home_root", c.JobHomeRoot}, {"job_state_dir", c.JobStateDir}}
	if c.JobHomeRegistry != "" {
		roots = append(roots, struct{ name, path string }{"job home registry", c.JobHomeRegistry})
	}
	for _, r := range roots {
		// Also refuses a root (or ancestor) the job could rename or replace.
		if err := ensureJobRoot(r.path, uint32(geteuid()), u.UID, u.GID); err != nil {
			return nil, fmt.Errorf("%s: %w", r.name, err)
		}
	}
	if c.SessionStore != "" { // empty only in a config that was not finished by Load
		if err := checkStoreParents(c.SessionStore, u.UID, u.GID); err != nil {
			return nil, fmt.Errorf("session_store: %w", err)
		}
	}
	if err := checkJobUIDsFile(u.UID, u.GID); err != nil {
		return nil, err
	}
	iso.Dirs = &claude.JobDirs{HomeRoot: c.JobHomeRoot, StateRoot: c.JobStateDir, UID: int(u.UID), GID: int(u.GID),
		Registry: c.JobHomeRegistry}
	return iso, nil
}

// absBinary resolves a binary name or path to an absolute path.
func absBinary(what, bin string) (string, error) {
	p := bin
	if !strings.ContainsRune(bin, '/') {
		var err error
		if p, err = exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("%s %q: %w", what, bin, err)
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", what, bin, err)
	}
	if fi, err := os.Stat(abs); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s %q (%s) is not a regular file", what, bin, abs)
	}
	return abs, nil
}

// checkNotJobWritable refuses a path the job user could modify: it checks the
// path and every directory and symlink above it, both as given and with symlinks
// resolved (a symlink in a writable directory can be re-pointed).
func checkNotJobWritable(path string, uid, gid uint32) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s is not an absolute path", path)
	}
	path = filepath.Clean(path)
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	paths := []string{path}
	if real != path {
		paths = append(paths, real)
	}
	for _, p := range paths {
		if err := walkNotJobWritable(p, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

func walkNotJobWritable(p string, uid, gid uint32) error {
	prefixes := []string{"/"}
	cur := ""
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if part == "" {
			continue
		}
		cur += "/" + part
		prefixes = append(prefixes, cur)
	}
	for _, q := range prefixes {
		fi, err := os.Lstat(q)
		if err != nil {
			return err
		}
		if jobCanWrite(fi, uid, gid) {
			return fmt.Errorf("%s is writable by the job user (uid %d, gid %d); a job could replace it. "+
				"Install it root-owned and not group/world-writable", q, uid, gid)
		}
	}
	return nil
}

// checkStoreParents refuses a session store whose parent directories (up to the
// root, as given and with symlinks resolved) the job user could modify, or that
// any group or other could (SWAPOS-83). The store itself is job-owned by design
// (ADR-0014 §2), so a job that could also write above it could rename or replace
// the whole store: swap in a tree of its own, a link to another place, or the
// transcripts the probe reads. A sticky directory such as /tmp does not count
// (an entry of someone else cannot be replaced there). A store that does not
// exist yet is checked through its deepest existing ancestor.
func checkStoreParents(store string, uid, gid uint32) error {
	store = filepath.Clean(store)
	if !filepath.IsAbs(store) {
		return fmt.Errorf("%s is not an absolute path", store)
	}
	if err := checkStickyParent(store, uid, gid); err != nil {
		return err
	}
	existing := filepath.Dir(store)
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		existing = filepath.Dir(existing)
	}
	if err := checkNotJobWritable(existing, uid, gid); err != nil {
		return fmt.Errorf("a directory above it: %w", err)
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	for _, p := range []string{existing, real} {
		if err := walkNoGroupOtherWrite(p); err != nil {
			return fmt.Errorf("a directory above it: %w", err)
		}
	}
	return nil
}

// checkStickyParent refuses a store whose parent is a sticky, world-writable
// directory (like /tmp). The sticky bit protects the entries
// of others, but the owner of an entry may rename or replace it: the job could
// swap the whole store (SWAPOS-83).
//
// The store is job-owned from the moment the daemon hands it over, so the check does
// not depend on who owns it now, or on whether it exists yet.
//
// A sticky parent that the job user itself can write (it owns it, or it is
// group-writable for the job's group) is refused as well.
func checkStickyParent(store string, uid, gid uint32) error {
	parent := filepath.Dir(store)
	pi, err := os.Stat(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the daemon creates it, root-owned and not sticky
	}
	if err != nil {
		return err
	}
	if !pi.IsDir() || pi.Mode()&fs.ModeSticky == 0 {
		return nil
	}
	perm := pi.Mode().Perm()
	st, ok := pi.Sys().(*syscall.Stat_t)
	jobWrites := !ok || st.Uid == uid || (perm&0o020 != 0 && st.Gid == gid)
	if perm&0o002 != 0 || jobWrites {
		return fmt.Errorf("%s will be owned by the job user and its parent %s is sticky and writable by the job user "+
			"(world-writable, or owned by or group-writable for the job user): the job could rename or replace the store. "+
			"Put it in a directory that only root can write", store, parent)
	}
	return nil
}

// walkNoGroupOtherWrite refuses p, or a directory above it, with a group or other
// write bit and no sticky bit.
func walkNoGroupOtherWrite(p string) error {
	cur := ""
	for _, part := range append([]string{""}, strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/")...) {
		if part != "" {
			cur += "/" + part
		}
		q := cur
		if q == "" {
			q = "/"
		}
		fi, err := os.Lstat(q)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() || fi.Mode()&fs.ModeSticky != 0 {
			continue // a link is checked through its resolved path
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s is writable by group or others (mode %04o); a job could replace what is below it. "+
				"Use mode 0755 or tighter", q, fi.Mode().Perm())
		}
	}
	return nil
}

// jobCanWrite reports whether a user with uid/gid (and no other groups) can
// modify or replace the entry: it owns it, or a group/other write bit applies.
// Group/other write on a sticky directory does not let the job replace entries
// it does not own, so it does not count (that is /tmp).
func jobCanWrite(fi fs.FileInfo, uid, gid uint32) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return true // cannot tell: refuse
	}
	if st.Uid == uid {
		return true
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return false // the permission bits of a symlink mean nothing
	}
	if fi.IsDir() && fi.Mode()&fs.ModeSticky != 0 {
		return false
	}
	perm := fi.Mode().Perm()
	return perm&0o002 != 0 || (perm&0o020 != 0 && st.Gid == gid)
}

// ensureJobRoot creates a per-job directory root (and missing parents) as 0711,
// or checks an existing one: owned by the daemon, no group/other write, and
// searchable by the job user.
//
// Order matters: first the deepest existing ancestor is checked (nobody the job
// could be, no job-writable directory on the way), and a root that is itself a
// symlink is refused. Only then is anything created, with mkdir and chmod done
// relative to an os.Root handle (never by path), and the result is verified on a
// directory fd opened with O_NOFOLLOW. uid and gid are the job user's.
func ensureJobRoot(path string, owner, uid, gid uint32) error {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s is not an absolute path", path)
	}
	existing := path
	var missing []string
	for {
		fi, err := os.Lstat(existing)
		if err == nil {
			if existing == path && fi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symlink; the job roots must be real directories", path)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append([]string{filepath.Base(existing)}, missing...)
		existing = filepath.Dir(existing)
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	if err := checkNotJobWritable(real, uid, gid); err != nil {
		return fmt.Errorf("cannot create %s below it: %w", path, err)
	}
	if len(missing) > 0 {
		if err := makeRootDirs(real, missing); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := checkNotJobWritable(path, uid, gid); err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", path)
	case !ok || st.Uid != owner:
		return fmt.Errorf("%s must be owned by the daemon's uid %d", path, owner)
	case fi.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s is writable by group or others (mode %04o)", path, fi.Mode().Perm())
	case fi.Mode().Perm()&0o001 == 0:
		return fmt.Errorf("%s (mode %04o) is not searchable by the job user: use mode 0711", path, fi.Mode().Perm())
	}
	return nil
}

// makeRootDirs creates the missing directories below base one by one as 0711,
// each relative to a handle on its parent.
func makeRootDirs(base string, names []string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := root.Mkdir(name, 0o711); err != nil {
			root.Close()
			return err
		}
		if err := root.Chmod(name, 0o711); err != nil { // not subject to the umask
			root.Close()
			return err
		}
		next, err := root.OpenRoot(name)
		root.Close()
		if err != nil {
			return err
		}
		root = next
	}
	return root.Close()
}

// jobUIDsFile lists the uids jobs run as, one per line (`#` comments allowed).
// Policy hooks use it to tell a job from a trusted caller (ADR-0014 §4), so the
// daemon refuses to start unless it is trustworthy and lists the job uid. A
// package variable so tests can point it elsewhere.
var (
	jobUIDsFile  = "/etc/swapos/job-uids"
	jobUIDsOwner = uint32(0) // the uid that must own it: root
)

const maxJobUIDsFile = 64 << 10

// checkJobUIDsFile requires jobUIDsFile to be a regular file (not a symlink)
// owned by root, not group/other-writable, in a place the job cannot write, and
// to list uid.
func checkJobUIDsFile(uid, gid uint32) error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s (create it root-owned, mode 0644, with one job uid per line, e.g. `echo %d > %s`)",
			jobUIDsFile, fmt.Sprintf(format, a...), uid, jobUIDsFile)
	}
	if fi, err := os.Lstat(jobUIDsFile); err != nil {
		return fail("%v", err)
	} else if fi.Mode()&fs.ModeSymlink != 0 {
		return fail("is a symlink")
	}
	f, err := os.OpenFile(jobUIDsFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fail("%v", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fail("%v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return fail("is not a regular file")
	case !ok || st.Uid != jobUIDsOwner:
		return fail("must be owned by uid %d", jobUIDsOwner)
	case fi.Mode().Perm()&0o022 != 0:
		return fail("is writable by group or others (mode %04o)", fi.Mode().Perm())
	}
	if err := checkNotJobWritable(jobUIDsFile, uid, gid); err != nil {
		return fail("%v", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxJobUIDsFile))
	if err != nil {
		return fail("%v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line == strconv.FormatUint(uint64(uid), 10) {
			return nil
		}
	}
	return fail("does not list the job uid %d", uid)
}
