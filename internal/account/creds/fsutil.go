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

const (
	prevSuffix = ".prev"
	tmpPrefix  = ".tmp-"
)

// staleTmpAge is how old a leftover temp file must be before it is swept.
var staleTmpAge = time.Minute

// euid is replaceable in tests (a foreign owner cannot be created otherwise).
var euid = os.Geteuid

func checkOwner(display string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %s: cannot read the owner", ErrInsecure, display)
	}
	if int(st.Uid) != euid() {
		return fmt.Errorf("%w: %s is owned by uid %d, want %d", ErrInsecure, display, st.Uid, euid())
	}
	return nil
}

// verifyRoot checks the directory a root is open on: a real directory owned by
// the euid with no group/other bits. A directory created by us is chmod-ed to
// 0700 through the open handle first (whatever the umask).
func verifyRoot(r *os.Root, display string, created bool) error {
	fi, err := r.Stat(".")
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrInsecure, display)
	}
	if err := checkOwner(display, fi); err != nil {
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
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s has mode %04o, want 0700", ErrInsecure, display, fi.Mode().Perm())
	}
	return nil
}

// openBase opens a root on a base directory (the source dir or the run dir).
// With create, a missing directory (and parents) is made. A missing directory
// without create wraps fs.ErrNotExist. The last component must not be a symlink.
func openBase(path string, create bool) (*os.Root, error) {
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
	if err := verifyRoot(r, path, created); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// openChild opens <parent>/<name> as a root. With create it makes the
// directory (Mkdir, then Lstat, then chmod through the handle).
func openChild(parent *os.Root, parentPath, name string, create bool) (*os.Root, error) {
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
	r, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := verifyRoot(r, display, created); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// readIn reads name inside r. The file must be a regular file owned by the
// euid with mode 0600 and within the size cap for its name. A missing file
// wraps fs.ErrNotExist.
func readIn(r *os.Root, display, name string) ([]byte, error) {
	path := filepath.Join(display, name)
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, path)
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s is a symlink", ErrInsecure, path)
		}
		return nil, err
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInsecure, path)
	}
	if err := checkOwner(path, fi); err != nil {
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
func writeIn(r *os.Root, name string, data []byte) (err error) {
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
