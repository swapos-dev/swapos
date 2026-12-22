package claude

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/safeopen"
)

// ErrNotSymlink means a path that must be a symlink into the shared store is a
// real file or directory. The runtime never deletes it.
var ErrNotSymlink = errors.New("claude: path exists and is not a symlink")

// Slug converts a working directory into Claude Code's project directory name:
// (ADR-0004: projects/<slug>.)
// Claude Code replaces every character that is not an ASCII letter or digit
// (checked against 84 real project directories, Claude Code 2.1.326).
func Slug(dir string) string {
	b := []byte(dir)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// checkID rejects values that would escape a directory when used as a path element.
func checkID(kind, v string) error {
	if !safeID.MatchString(v) || strings.Contains(v, "..") {
		return fmt.Errorf("claude: invalid %s %q", kind, v)
	}
	return nil
}

// newUUID returns a random (version 4) UUID.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ErrUnsafeStore means something in the session store or in the account's config
// dir is not what the daemon expects (a symlink or a file where a directory must
// be). With a job user these trees are writable by the job, so the daemon never
// follows such a path; nothing was written outside the tree.
var ErrUnsafeStore = errors.New("claude: unsafe path in the session store or config dir")

// noOwner leaves the owner of the store and config subdirectories unchanged.
const noOwner = -1

// ensureLinks points one account's config dir at the shared session store
// (ADR-0004 spike 2): projects/<slug> and file-history/<session>.
//
// owner is the uid that owns the store and the directories made in the config dir
// (ADR-0014: the job user, because the job writes transcripts there); noOwner
// keeps the daemon uid. The config dir and the store are job-writable when an
// owner is set, so every operation goes through an *os.Root opened on them and
// through open descriptors: a symlink planted in any component can neither
// redirect a mkdir, chmod, chown or link, nor be followed. Nothing is ever
// chmod-ed or chown-ed by path.
//
// ensureLinks opens configDir by path, which is only safe while nobody else can
// write on the way to it: the dev harness (owner == noOwner) and tests. The
// runtime with a job user must use ensureLinksRoot on a root obtained through
// the root-owned handle chain (creds.Materializer.OpenConfigRoot).
func ensureLinks(configDir, store, workDir, session string, owner int) error {
	// The config dir is made only without a job user (dev harness); with one it was
	// materialized by creds.Materializer.Acquire and a missing dir is an error.
	// Its own mode and owner are not touched here.
	cr, err := openRootChecked(configDir, owner == noOwner, owner != noOwner)
	if err != nil {
		return err
	}
	defer cr.Close()
	return ensureLinksRoot(cr, store, workDir, session, owner)
}

// links makes the session links for a job. With a job user the config dir root
// comes from cfg.ConfigRoot (never opened by path); otherwise by path as before.
func (r *Runtime) links(account, configDir, workDir, session string, owner int) error {
	c := r.cfg
	if c.JobUID == nil {
		return ensureLinks(configDir, c.Store, workDir, session, owner)
	}
	cr, err := c.ConfigRoot(account)
	if err != nil {
		return fmt.Errorf("claude: open config dir of %q: %w", account, err)
	}
	defer cr.Close()
	return ensureLinksRoot(cr, c.Store, workDir, session, owner)
}

// checkLockDir refuses a lock dir that is the session store or inside it (the
// store is job-writable with a job user), after resolving symlinks of what exists.
func checkLockDir(lockDir, store string) error {
	l, s := resolveExisting(lockDir), resolveExisting(store)
	if l == s || strings.HasPrefix(l, s+string(filepath.Separator)) {
		return fmt.Errorf("%w: lock dir %s is inside the session store", ErrUnsafeStore, lockDir)
	}
	return nil
}

// resolveExisting cleans p and resolves symlinks of its longest existing prefix.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; cur = filepath.Dir(cur) {
		if rp, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(rp, rest)
		}
		if filepath.Dir(cur) == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// ensureLinksRoot is ensureLinks on an already opened config dir root. It never
// reopens the config dir by path.
func ensureLinksRoot(cr *os.Root, store, workDir, session string, owner int) error {
	slug := Slug(workDir)
	if err := checkID("session", session); err != nil {
		return err
	}
	if slug == "" || strings.ContainsRune(slug, '/') || slug == ".." {
		return fmt.Errorf("claude: bad working directory %q", workDir)
	}
	sr, err := openPrivateRoot(store, owner, owner != noOwner)
	if err != nil {
		return err
	}
	defer sr.Close()
	pairs := []struct{ linkDir, link, storeRel string }{
		{"projects", slug, slug},
		{"file-history", session, filepath.Join("file-history", session)},
	}
	for _, p := range pairs {
		if err := mkdirPrivateIn(sr, p.storeRel, owner); err != nil {
			return err
		}
		if err := mkdirPrivateIn(cr, p.linkDir, owner); err != nil {
			return err
		}
		// The link goes into linkDir opened as a root of its own: a name in the
		// job-owned config dir swapped for a link between the steps is refused.
		ld, err := subRoot(cr, p.linkDir)
		if err != nil {
			return err
		}
		err = linkTo(ld, p.link, filepath.Join(store, p.storeRel))
		_ = ld.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// subRoot opens the directory name (one element) of r as a root of its own, never
// through a symlink, also not one that stays inside r (safeopen.SubRoot). A
// refusal is ErrUnsafeStore.
func subRoot(r *os.Root, name string) (*os.Root, error) {
	sub, err := safeopen.SubRoot(r, name)
	if errors.Is(err, safeopen.ErrUnsafe) {
		return nil, fmt.Errorf("%w: %v", ErrUnsafeStore, err)
	}
	return sub, err
}

// openPrivateRoot opens dir (made if missing, with its parents) as an os.Root and
// makes it 0700, and owner's when set, through the open handle. The path up to dir
// is the daemon's own (state dir, store parent); only dir's contents are
// job-writable. With strict the last component must not be a symlink.
func openPrivateRoot(dir string, owner int, strict bool) (*os.Root, error) {
	r, err := openRootChecked(dir, true, strict)
	if err != nil {
		return nil, err
	}
	if err := fixDir(r, ".", owner); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// openRootChecked opens dir as an os.Root. With create a missing dir is made
// (0700). With strict a symlink or non-directory as the last component is
// ErrUnsafeStore.
func openRootChecked(dir string, create, strict bool) (*os.Root, error) {
	dir = filepath.Clean(dir)
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if strict {
		fi, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, fmt.Errorf("%w: %s", ErrUnsafeStore, dir)
		}
	}
	return os.OpenRoot(dir)
}

// escapes reports os.Root's refusal of a path that leaves the root (a planted
// symlink that points outside): the operation did not happen.
func escapes(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

// fixDir sets mode 0700 (and the owner, when set) on directory name (one element,
// or ".") of r through a descriptor opened with O_NOFOLLOW|O_DIRECTORY|O_NONBLOCK:
// a symlink or a file there is ErrUnsafeStore, never followed. os.Root follows a
// symlink that stays inside the root even with O_NOFOLLOW, so the descriptor must
// also be the very directory the Lstat saw.
func fixDir(r *os.Root, name string, owner int) error {
	display := filepath.Join(r.Name(), name)
	li, err := r.Lstat(name)
	if err != nil {
		return err
	}
	if !li.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUnsafeStore, display)
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || escapes(err) {
			return fmt.Errorf("%w: %s is not a directory", ErrUnsafeStore, display)
		}
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return err
	} else if !os.SameFile(li, fi) {
		return fmt.Errorf("%w: %s changed while it was opened", ErrUnsafeStore, display)
	}
	if err := f.Chmod(0o700); err != nil {
		return err
	}
	if owner != noOwner {
		return f.Chown(owner, -1)
	}
	return nil
}

// mkdirPrivateIn creates rel (and parents) inside r and forces mode 0700 (and
// the owner) on every component regardless of the umask: the store holds
// transcripts with account details (ADR-0004). A component that is a symlink or
// not a directory is ErrUnsafeStore.
func mkdirPrivateIn(r *os.Root, rel string, owner int) error {
	// One component at a time, each opened as a root of its own, so a component
	// swapped for a link inside the tree is never walked through.
	cur := r
	for _, c := range strings.Split(filepath.ToSlash(rel), "/") {
		if err := cur.Mkdir(c, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := fixDir(cur, c, owner); err != nil {
			return err
		}
		next, err := subRoot(cur, c)
		if err != nil {
			return err
		}
		if cur != r {
			_ = cur.Close()
		}
		cur = next
	}
	if cur != r {
		_ = cur.Close()
	}
	return nil
}

// linkTo makes link (relative to r) a symlink to target. A wrong symlink is
// replaced; anything that is not a symlink is an error. Everything runs inside r.
func linkTo(r *os.Root, link, target string) error {
	fi, err := r.Lstat(link)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		if cur, err := r.Readlink(link); err == nil && cur == target {
			return nil
		}
		if err := r.Remove(link); err != nil { // removes the link only
			return err
		}
	case err == nil:
		return fmt.Errorf("%w: %s", ErrNotSymlink, filepath.Join(r.Name(), link))
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	// The name stays root's: changing the owner of a name in a job-owned dir is
	// not ours to do (and Lchown on a raced name is dangerous).
	return r.Symlink(target, link)
}

// sessionLock is an flock on <lock dir>/<session>.lock plus a process-local
// registry: never two processes on one session id.
type sessionLock struct {
	f *os.File
}

// acquireFileLock takes the flock for session in lockDir. With a job user, lockDir
// is a root-only directory outside the job-writable session store (ADR-0014:
// <state_dir>/locks), so a job cannot pre-lock, replace or symlink the files. It
// is still opened through an os.Root and the file with O_NOFOLLOW, regular files
// only, so a symlink planted anyway is an error and nothing outside is created.
func acquireFileLock(lockDir, session string) (*sessionLock, error) {
	if err := checkID("session", session); err != nil {
		return nil, err
	}
	r, err := openRootChecked(lockDir, true, true)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	// The lock dir must be ours (the daemon's euid) with mode 0700: refused, not
	// repaired, otherwise (ADR-0014: root-only, outside the job-writable store).
	if fi, err := r.Stat("."); err != nil {
		return nil, err
	} else if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("%w: lock dir %s must be owned by the daemon with mode 0700", ErrUnsafeStore, lockDir)
	}
	f, err := r.OpenFile(session+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || escapes(err) {
			return nil, fmt.Errorf("%w: lock file for %s is a symlink", ErrUnsafeStore, session)
		}
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: lock file for %s is not a regular file", ErrUnsafeStore, session)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return &sessionLock{f: f}, nil
}

func (l *sessionLock) release() {
	if l != nil && l.f != nil {
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		_ = l.f.Close()
	}
}

// Transcript returns the job's main transcript path in the shared store
// (<store>/<slug>/<session>.jsonl). It is the probe's Locate: a job without a
// session yet reports fs.ErrNotExist.
func (r *Runtime) Transcript(j *job.Job) (string, error) {
	if j.Session == "" {
		return "", fs.ErrNotExist
	}
	if err := checkID("session", j.Session); err != nil {
		return "", err
	}
	dir, err := r.sessionDir(j.ID)
	if err != nil {
		return "", err
	}
	return filepath.Join(r.cfg.Store, Slug(dir), j.Session+".jsonl"), nil
}

// sessionDir is the directory a job's session is filed under: the resolved one
// recorded at its first start, which is the agent's cwd; without a record (no
// ResolvedDir, or the job has not started) the spec's, cleaned.
func (r *Runtime) sessionDir(jobID string) (string, error) {
	if r.cfg.ResolvedDir != nil {
		switch dir, err := r.cfg.ResolvedDir(jobID); {
		case err == nil:
			return dir, nil
		case !errors.Is(err, job.ErrNotFound):
			return "", fmt.Errorf("claude: recorded working directory of %s: %w", jobID, err)
		}
	}
	spec, err := r.cfg.Specs(jobID)
	if err != nil {
		return "", err
	}
	return filepath.Clean(spec.Dir), nil
}
