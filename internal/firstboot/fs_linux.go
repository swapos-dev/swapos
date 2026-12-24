package firstboot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// All file access in directories that somebody else could write (a user's home)
// or that must be checked before use (the config) goes through open directory
// handles and openat with O_NOFOLLOW: a name is resolved once, and a symlink is
// never followed.

// openDirNoFollow opens a directory whose last component is not a symlink.
func openDirNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open directory %s (a symlink is refused): %w", path, err)
	}
	return f, nil
}

// openAt opens name, one path component, in the directory dir.
func openAt(dir *os.File, name string, flags int, perm uint32) (*os.File, error) {
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
		return nil, fmt.Errorf("invalid file name %q", name)
	}
	path := filepath.Join(dir.Name(), name)
	for {
		fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, perm)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return nil, &fs.PathError{Op: "openat", Path: path, Err: err}
		}
		return os.NewFile(uintptr(fd), path), nil
	}
}

func openDirAt(dir *os.File, name string) (*os.File, error) {
	return openAt(dir, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
}

// mkdirAt creates a directory; an existing name is not an error here, the
// following open checks what it is.
func mkdirAt(dir *os.File, name string, perm uint32) (created bool, err error) {
	err = syscall.Mkdirat(int(dir.Fd()), name, perm)
	if errors.Is(err, syscall.EEXIST) {
		return false, nil
	}
	if err != nil {
		return false, &fs.PathError{Op: "mkdirat", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	return true, nil
}

// readRegular reads name in dir. It must be a regular file with a single link,
// and no larger than limit. check, if set, sees the attributes of the open file.
func readRegular(dir *os.File, name string, limit int64, check func(path string, fi fs.FileInfo) error) ([]byte, error) {
	// O_NONBLOCK: opening a FIFO must not hang.
	f, err := openAt(dir, name, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", f.Name())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return nil, fmt.Errorf("%s has more than one link", f.Name())
	}
	if check != nil {
		if err := check(f.Name(), fi); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", f.Name(), limit)
	}
	return data, nil
}

// writeAtomic replaces name in dir with a new file: a temporary file gets the
// content, owner and mode through its handle, is synced and then renamed over
// name. validate, if set, runs on the finished temporary file before the rename.
// The temporary name starts with a dot and ends in ".tmp", so that no program
// takes it for a configuration file.
func (s *system) writeAtomic(dir *os.File, name string, data []byte, uid, gid int, mode fs.FileMode,
	validate func(tmpPath string) error) (err error) {
	return s.writeAtomicFlags(dir, name, data, uid, gid, mode, validate, 0)
}

// writeNew is writeAtomic that never replaces an existing name: it fails with
// EEXIST (errors.Is(err, fs.ErrExist)) when name appeared meanwhile. Where the
// file system does not support RENAME_NOREPLACE, a hard link of the temporary
// file onto name gives the same guarantee: link(2) never replaces either.
func (s *system) writeNew(dir *os.File, name string, data []byte, uid, gid int, mode fs.FileMode) error {
	return s.writeAtomicFlags(dir, name, data, uid, gid, mode, nil, unix.RENAME_NOREPLACE)
}

// renameat2 is unix.Renameat2; tests replace it to act as a file system without
// RENAME_NOREPLACE.
var renameat2 = unix.Renameat2

func (s *system) writeAtomicFlags(dir *os.File, name string, data []byte, uid, gid int, mode fs.FileMode,
	validate func(tmpPath string) error, renameFlags uint) (err error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := "." + name + "." + hex.EncodeToString(rnd[:]) + ".tmp"
	f, err := openAt(dir, tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		_ = f.Close()
		if !renamed {
			_ = syscall.Unlinkat(int(dir.Fd()), tmp)
		}
	}()
	if err := s.chown(f, uid, gid); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(f.Name()); err != nil {
			return err
		}
	}
	err = renameat2(int(dir.Fd()), tmp, int(dir.Fd()), name, renameFlags)
	if renameFlags&unix.RENAME_NOREPLACE != 0 && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)) {
		// No RENAME_NOREPLACE here: link the temporary file onto name (EEXIST
		// if name exists); the deferred unlink then drops the temporary name.
		if err := unix.Linkat(int(dir.Fd()), tmp, int(dir.Fd()), name, 0); err != nil {
			return &fs.PathError{Op: "linkat", Path: filepath.Join(dir.Name(), name), Err: err}
		}
		// name is in place; a temporary name that cannot be removed is no
		// reason to report the write as failed.
		_ = syscall.Unlinkat(int(dir.Fd()), tmp)
		renamed = true
		return dir.Sync()
	}
	if err != nil {
		return &fs.PathError{Op: "renameat", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	renamed = true
	return dir.Sync()
}
