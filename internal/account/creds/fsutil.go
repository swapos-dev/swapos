package creds

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// All file work inside an account directory goes through an *os.Root opened on
// it, so a symlink in any component can never lead outside the directory.
//
// With a job user (ADR-0014) the account's run copy is owned by the job uid while
// a job runs, so everything in it is untrusted input: owners are checked against
// the daemon euid and the one job uid, and nothing is ever chmod-ed or chown-ed
// by path.

const (
	prevSuffix = ".prev"
	tmpPrefix  = ".tmp-"
)

// noJob means "no job uid is expected to own anything".
const noJob = -1

// staleTmpAge is how old a leftover temp file must be before it is swept.
var staleTmpAge = time.Minute

// euid is replaceable in tests (a foreign owner cannot be created otherwise).
var euid = os.Geteuid

func checkOwner(display string, fi fs.FileInfo) error { return checkOwnerJob(display, fi, noJob) }

// checkOwnerJob accepts the daemon's euid and, when job >= 0 (a job runs on the
// account), the job uid. Any other owner is ErrInsecure.
func checkOwnerJob(display string, fi fs.FileInfo, job int) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %s: cannot read the owner", ErrInsecure, display)
	}
	if int(st.Uid) == euid() || (job >= 0 && int(st.Uid) == job) {
		return nil
	}
	if job >= 0 {
		return fmt.Errorf("%w: %s is owned by uid %d, want %d or %d", ErrInsecure, display, st.Uid, euid(), job)
	}
	return fmt.Errorf("%w: %s is owned by uid %d, want %d", ErrInsecure, display, st.Uid, euid())
}

// verifyRoot checks the directory a root is open on: a real directory owned by
// the euid with no group/other bits. A directory created by us is chmod-ed to
// 0700 through the open handle first (whatever the umask).
func verifyRoot(r *os.Root, display string, created bool) error {
	return verifyRootOpt(r, display, created, noJob, 0o700)
}

// verifyRootOpt is verifyRoot with an accepted job owner and the widest mode
// allowed (the run dir may be 0711 so a job can reach its own <account>/).
func verifyRootOpt(r *os.Root, display string, created bool, job int, maxMode fs.FileMode) error {
	fi, err := r.Stat(".")
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrInsecure, display)
	}
	if err := checkOwnerJob(display, fi, job); err != nil {
		return err
	}
	if created {
		d, err := r.Open(".")
		if err != nil {
			return err
		}
		err = d.Chmod(0o700)
		_ = d.Close()
		if err != nil {
			return err
		}
		if fi, err = r.Stat("."); err != nil {
			return err
		}
	}
	if fi.Mode().Perm()&^maxMode != 0 || fi.Mode().Perm()&0o700 != 0o700 {
		return fmt.Errorf("%w: %s has mode %04o, want %04o", ErrInsecure, display, fi.Mode().Perm(), maxMode)
	}
	return nil
}

// openBase opens a root on a base directory (the source dir or the run dir).
// With create, a missing directory (and parents) is made. A missing directory
// without create wraps fs.ErrNotExist. The last component must not be a symlink.
func openBase(path string, create bool) (*os.Root, error) {
	return openBaseOpt(path, create, noJob, 0o700)
}

func openBaseOpt(path string, create bool, job int, maxMode fs.FileMode) (*os.Root, error) {
	created := false
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		created = true
		fi, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, path)
	}
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if err := sameAsLstat(r, fi, path); err != nil {
		_ = r.Close()
		return nil, err
	}
	if err := verifyRootOpt(r, path, created, job, maxMode); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// openChild opens <parent>/<name> as a root. With create it makes the
// directory (Mkdir, then Lstat, then chmod through the handle).
func openChild(parent *os.Root, parentPath, name string, create bool) (*os.Root, error) {
	return openChildOpt(parent, parentPath, name, create, noJob)
}

// openChildOpt is openChild that also accepts a directory owned by job (>= 0).
func openChildOpt(parent *os.Root, parentPath, name string, create bool, job int) (*os.Root, error) {
	display := filepath.Join(parentPath, name)
	created := false
	fi, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) && create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		created = true
		fi, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, display)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrInsecure, display)
	}
	if testHookAfterLstat != nil {
		testHookAfterLstat(display)
	}
	// "name/." opens name as an intermediate component, which must be a directory:
	// a FIFO swapped in after the Lstat fails at once instead of blocking the caller
	// (who holds the account's lock).
	r, err := parent.OpenRoot(name + "/.")
	if err != nil {
		if escapesRoot(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s was swapped for a link or another type", ErrInsecure, display)
		}
		return nil, err
	}
	// The handle must be the very directory the Lstat saw (same device and inode):
	// a name swapped between the two calls (rename, RENAME_EXCHANGE) is refused.
	if err := sameAsLstat(r, fi, display); err != nil {
		_ = r.Close()
		return nil, err
	}
	if err := verifyRootOpt(r, display, created, job, 0o700); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// testHookAfterLstat runs between the Lstat and the open of a directory; tests
// use it to swap the directory for a symlink, as a racing job could.
var testHookAfterLstat func(display string)

// testHookAfterLstatFile is the same between the Lstat and the open of a file.
var testHookAfterLstatFile func(display string)

// openRO opens the entry name of r read-only for a daemon walk through a job-owned
// tree: O_NONBLOCK so a FIFO swapped in after the Lstat cannot block the caller
// (who holds the account's lock), O_NOFOLLOW and O_NOCTTY. os.Root follows a
// symlink that stays inside the root even with O_NOFOLLOW, so the caller compares
// the descriptor with the Lstat it took (sameFileAs).
func openRO(r *os.Root, name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
}

// sameFileAs returns the descriptor's FileInfo, or errUnlinked unless the open
// file is the very file before describes (same device and inode): a name swapped
// between the Lstat and the open (a rename, or a symlink that Root followed inside
// itself) is refused.
func sameFileAs(f *os.File, before fs.FileInfo) (fs.FileInfo, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, fi) {
		return nil, errUnlinked
	}
	return fi, nil
}

func escapesRoot(err error) bool {
	return err != nil && strings.Contains(err.Error(), "path escapes from parent")
}

// sameAsLstat checks that the open root is a directory with the same device and
// inode as before.
func sameAsLstat(r *os.Root, before fs.FileInfo, display string) error {
	fi, err := r.Stat(".")
	if err != nil {
		return err
	}
	if !fi.IsDir() || !os.SameFile(before, fi) {
		return fmt.Errorf("%w: %s changed while it was opened", ErrInsecure, display)
	}
	return nil
}

// OpenConfigRoot returns an *os.Root on the account's CLAUDE_CONFIG_DIR
// (<RunDir>/<account>/config), for the daemon's own work in a job-owned tree
// (links into the session store). It is opened only through the root-owned run dir
// handle: run dir, then <account>, then config, each checked (not a symlink, same
// device and inode as the Lstat, a directory, owned by the daemon or the job uid,
// mode 0700). The path is never opened as a whole, so a name the job swapped for a
// symlink or another directory is refused. The caller closes the root. The run copy
// must exist (Acquire); a missing one wraps fs.ErrNotExist.
func (m *Materializer) OpenConfigRoot(account string) (*os.Root, error) {
	if err := ValidAccount(account); err != nil {
		return nil, err
	}
	defer m.lock(account)()
	rr, err := m.openRunRoot(false)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	ac, cfg, err := m.openAccount(rr, account, false, m.jobUIDOf(account))
	if err != nil {
		return nil, err
	}
	_ = ac.Close()
	return cfg, nil
}

// ReadConfigFile returns an allowlisted file (CredentialsFile or ProfileFile) of
// the account's run copy, for readers outside this package (the usage poller reads
// the access token through it). It goes through the same checks as Sync: the
// handle chain from the run dir, the owner rule (daemon or job uid), no symlink,
// regular file with one link, mode 0600, size cap, and it holds the account's
// lock. A missing file wraps fs.ErrNotExist; a file that fails a check is
// ErrInsecure (and counted, see InsecureCount).
func (m *Materializer) ReadConfigFile(account, name string) ([]byte, error) {
	if err := ValidAccount(account); err != nil {
		return nil, err
	}
	if !allowed(name) {
		return nil, fmt.Errorf("%w: %q", ErrBadFile, name)
	}
	defer m.lock(account)()
	rr, err := m.openRunRoot(false)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	job := m.ownerRule(rr, account)
	ac, cfg, err := m.openAccount(rr, account, false, job)
	if err != nil {
		m.noteInsecure(account, []error{err})
		return nil, err
	}
	defer ac.Close()
	defer cfg.Close()
	b, err := readInJob(cfg, m.ConfigDir(account), name, job)
	if err != nil {
		m.noteInsecure(account, []error{err})
		return nil, err
	}
	return b, nil
}

// readIn reads name inside r. The file must be a regular file owned by the
// euid with mode 0600 and within the size cap for its name. A missing file
// wraps fs.ErrNotExist.
func readIn(r *os.Root, display, name string) ([]byte, error) {
	return readInJob(r, display, name, noJob)
}

// readInJob is readIn that also accepts a file owned by the job uid (job >= 0).
func readInJob(r *os.Root, display, name string, job int) ([]byte, error) {
	// A file renamed over between the Lstat and the open has no link left (0): read
	// the new one.
	for try := 0; ; try++ {
		b, err := readInJobOnce(r, display, name, job)
		if errors.Is(err, errUnlinked) && try < 3 {
			continue
		}
		if errors.Is(err, errUnlinked) {
			return nil, fmt.Errorf("%w: %s keeps changing", ErrInsecure, filepath.Join(display, name))
		}
		return b, err
	}
}

var errUnlinked = errors.New("creds: file was replaced while it was read")

func readInJobOnce(r *os.Root, display, name string, job int) ([]byte, error) {
	path := filepath.Join(display, name)
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, path)
	}
	if !fi.Mode().IsRegular() { // a FIFO or device is never opened
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInsecure, path)
	}
	if testHookAfterLstatFile != nil {
		testHookAfterLstatFile(path)
	}
	f, err := openRO(r, name)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || escapesRoot(err) {
			return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, path)
		}
		return nil, err
	}
	defer f.Close()
	fi, err = sameFileAs(f, fi)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInsecure, path)
	}
	if err := checkOwnerJob(path, fi, job); err != nil {
		return nil, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink == 0 {
		return nil, errUnlinked
	}
	if err := checkLinks(path, fi); err != nil {
		return nil, err
	}
	if fi.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("%w: %s has mode %04o, want 0600", ErrInsecure, path, fi.Mode().Perm())
	}
	limit := maxSize(name)
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: %s is too large", ErrBadFile, path)
	}
	return b, nil
}

// writeIn atomically replaces name inside r: temp file (0600) in the same
// directory, fsync, rename, fsync of the directory.
func writeIn(r *os.Root, name string, data []byte) error {
	return writeInOwner(r, name, data, noJob)
}

// writeInOwner is writeIn that hands the new file to owner (when >= 0) through the
// open descriptor, so a job-owned directory keeps job-readable files.
func writeInOwner(r *os.Root, name string, data []byte, owner int) (err error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := tmpPrefix + hex.EncodeToString(rnd[:])
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = r.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		return err
	}
	if owner >= 0 && owner != euid() {
		if err = f.Chown(owner, -1); err != nil {
			return err
		}
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = r.Rename(tmp, name); err != nil {
		return err
	}
	return syncRoot(r)
}

func syncRoot(r *os.Root) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// sweepTmp removes temp files older than staleTmpAge left by a crashed write.
// Best effort: errors are ignored.
func sweepTmp(r *os.Root) {
	d, err := r.Open(".")
	if err != nil {
		return
	}
	names, _ := d.Readdirnames(-1)
	_ = d.Close()
	for _, n := range names {
		if !strings.HasPrefix(n, tmpPrefix) {
			continue
		}
		fi, err := r.Lstat(n)
		if err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < staleTmpAge {
			continue
		}
		_ = r.Remove(n)
	}
}

// handOver gives the directory r is open on, and everything below it, to uid:
// directories 0700, regular files 0600, symlinks only re-owned (Lchown). It
// works through the root and open descriptors only: a path component swapped for
// a symlink can never redirect it. A non-regular, non-dir, non-link entry
// (device, fifo, socket) is an ErrInsecure error. gid -1 keeps the group.
func handOver(r *os.Root, display string, uid, gid int) error {
	n := 0
	return handOverDir(r, display, uid, gid, 0, &n)
}

// Bounds of handOver: a job-built tree can be arbitrarily deep or wide, and the
// walk holds the account lock. Over a bound the copy is kept and ErrInsecure
// returned. Variables so tests can lower them.
var (
	handOverMaxDepth   = 16
	handOverMaxPerDir  = 4096
	handOverMaxEntries = 65536
)

// handOver does not chown symlinks: the name belongs to the job's directory and
// changing the owner of a name there is not ours to do. Regular files must have
// exactly one link (a hard link to a file outside the tree would otherwise be
// chowned through the descriptor).
func handOverDir(r *os.Root, display string, uid, gid, depth int, total *int) error {
	if depth > handOverMaxDepth {
		return fmt.Errorf("%w: %s is nested deeper than %d levels", ErrInsecure, display, handOverMaxDepth)
	}
	if err := r.Lchown(".", uid, gid); err != nil {
		return fmt.Errorf("creds: hand over %s: %w", display, unwrapPath(err))
	}
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	if err := d.Chmod(0o700); err != nil {
		_ = d.Close()
		return err
	}
	names, err := d.Readdirnames(handOverMaxPerDir + 1)
	_ = d.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(names) > handOverMaxPerDir {
		return fmt.Errorf("%w: %s holds more than %d entries", ErrInsecure, display, handOverMaxPerDir)
	}
	for _, n := range names {
		if *total++; *total > handOverMaxEntries {
			return fmt.Errorf("%w: %s holds more than %d entries in all", ErrInsecure, display, handOverMaxEntries)
		}
		fi, err := r.Lstat(n)
		if err != nil {
			return err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			// left as it is
		case fi.IsDir():
			sub, err := r.OpenRoot(n + "/.") // as an intermediate component: a FIFO fails at once
			if err != nil {
				if escapesRoot(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
					return fmt.Errorf("%w: %s changed while it was walked", ErrInsecure, filepath.Join(display, n))
				}
				return err
			}
			if err := sameAsLstat(sub, fi, filepath.Join(display, n)); err != nil {
				_ = sub.Close()
				return err
			}
			err = handOverDir(sub, filepath.Join(display, n), uid, gid, depth+1, total)
			_ = sub.Close()
			if err != nil {
				return err
			}
		case fi.Mode().IsRegular():
			if testHookAfterLstatFile != nil {
				testHookAfterLstatFile(filepath.Join(display, n))
			}
			f, err := openRO(r, n)
			if err != nil {
				return fmt.Errorf("%w: %s: %v", ErrInsecure, filepath.Join(display, n), unwrapPath(err))
			}
			ffi, err := sameFileAs(f, fi)
			if errors.Is(err, errUnlinked) {
				err = fmt.Errorf("%w: %s changed while it was walked", ErrInsecure, filepath.Join(display, n))
			}
			if err == nil {
				if !ffi.Mode().IsRegular() {
					err = fmt.Errorf("%w: %s is not a regular file", ErrInsecure, filepath.Join(display, n))
				} else {
					err = checkLinks(filepath.Join(display, n), ffi)
				}
			}
			if err == nil {
				if err = f.Chown(uid, gid); err == nil {
					err = f.Chmod(0o600)
				}
				if err != nil {
					err = fmt.Errorf("creds: hand over %s: %w", filepath.Join(display, n), unwrapPath(err))
				}
			}
			_ = f.Close()
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: %s is not a regular file, directory or symlink", ErrInsecure, filepath.Join(display, n))
		}
	}
	return nil
}

// checkLinks refuses a regular file with more than one link: a job can hard-link
// a file it cannot write (a root-owned one) into its tree, and the daemon would
// then chown or trust it.
func checkLinks(display string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %s: cannot read the link count", ErrInsecure, display)
	}
	if st.Nlink != 1 {
		return fmt.Errorf("%w: %s has %d hard links", ErrInsecure, display, st.Nlink)
	}
	return nil
}

// protectedHardlinksPath is replaceable in tests.
var protectedHardlinksPath = "/proc/sys/fs/protected_hardlinks"

// CheckProtectedHardlinks reports an error unless the kernel's
// fs.protected_hardlinks is 1: without it a job user can hard-link files it does
// not own into its tree. The daemon calls it at start when job_user is set and
// refuses to run isolated jobs on a host where it fails.
func CheckProtectedHardlinks() error {
	b, err := os.ReadFile(protectedHardlinksPath)
	if err != nil {
		return fmt.Errorf("creds: cannot read fs.protected_hardlinks: %w", unwrapPath(err))
	}
	if strings.TrimSpace(string(b)) != "1" {
		return fmt.Errorf("creds: fs.protected_hardlinks is %q, want 1 (set sysctl fs.protected_hardlinks=1)", strings.TrimSpace(string(b)))
	}
	return nil
}
