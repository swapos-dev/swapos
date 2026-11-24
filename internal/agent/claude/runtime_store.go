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

// ensureLinks points one account's config dir at the shared session store
// (ADR-0004 spike 2): projects/<slug> and file-history/<session>.
func ensureLinks(configDir, store, workDir, session string) error {
	slug := Slug(workDir)
	if err := checkID("session", session); err != nil {
		return err
	}
	if slug == "" || strings.ContainsRune(slug, '/') || slug == ".." {
		return fmt.Errorf("claude: bad working directory %q", workDir)
	}
	pairs := [][2]string{
		{filepath.Join(configDir, "projects", slug), filepath.Join(store, slug)},
		{filepath.Join(configDir, "file-history", session), filepath.Join(store, "file-history", session)},
	}
	for _, p := range pairs {
		if err := mkdirPrivate(p[1]); err != nil {
			return err
		}
		if parent := filepath.Dir(p[1]); parent != filepath.Clean(store) {
			if err := os.Chmod(parent, 0o700); err != nil { // e.g. <store>/file-history
				return err
			}
		}
		if err := mkdirPrivate(filepath.Dir(p[0])); err != nil {
			return err
		}
		if err := linkTo(p[0], p[1]); err != nil {
			return err
		}
	}
	return nil
}

// mkdirPrivate creates dir (and parents) and forces mode 0700 on dir itself
// regardless of the umask: the store holds transcripts with account details
// (ADR-0004), so it is root-only.
func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// linkTo makes link a symlink to target. A wrong symlink is replaced; anything
// that is not a symlink is an error.
func linkTo(link, target string) error {
	fi, err := os.Lstat(link)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		if cur, err := os.Readlink(link); err == nil && cur == target {
			return nil
		}
		if err := os.Remove(link); err != nil { // removes the link only
			return err
		}
	case err == nil:
		return fmt.Errorf("%w: %s", ErrNotSymlink, link)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	return os.Symlink(target, link)
}

// sessionLock is an flock on <store>/locks/<session>.lock plus a process-local
// registry: never two processes on one session id.
type sessionLock struct {
	f *os.File
}

func acquireFileLock(store, session string) (*sessionLock, error) {
	dir := filepath.Join(store, "locks")
	if err := mkdirPrivate(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, session+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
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
	spec, err := r.cfg.Specs(j.ID)
	if err != nil {
		return "", err
	}
	return filepath.Join(r.cfg.Store, Slug(spec.Dir), j.Session+".jsonl"), nil
}
