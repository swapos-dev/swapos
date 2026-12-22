// Package safeopen opens files and directories that a job can rewrite at any
// time (ADR-0014 §2). Every helper works on an *os.Root, one path component at a
// time, and treats a symlink at any component, also one that stays inside the
// root, as an error: os.Root alone follows such a link even with O_NOFOLLOW.
// Nothing here blocks: a FIFO swapped in for a file or directory is refused before
// it is opened, and a file is opened with O_NONBLOCK and O_NOCTTY, so a caller
// holding a lock never waits on a job.
package safeopen

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnsafe wraps every refusal: a symlink, a FIFO, a device, a directory where
// a file must be, or an entry that changed while it was opened.
var ErrUnsafe = errors.New("safeopen: unsafe path")

func unsafef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsafe, fmt.Sprintf(format, a...))
}

// SubRoot opens the directory name (one path element) of r as a Root. A symlink,
// a FIFO or any other non-directory is ErrUnsafe.
//
// Root.OpenRoot(name) alone is not enough for a job-writable name: it opens a
// FIFO without O_DIRECTORY and blocks, and it follows a symlink that stays inside
// r. The trailing "." makes the kernel open name as an intermediate component,
// which must be a directory (a FIFO fails at once); comparing with the Lstat
// refuses a symlink, also one swapped in between the two calls.
func SubRoot(r *os.Root, name string) (*os.Root, error) {
	if err := checkElem(name); err != nil {
		return nil, err
	}
	display := filepath.Join(r.Name(), name)
	li, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !li.IsDir() {
		return nil, unsafef("%s is not a directory", display)
	}
	next, err := r.OpenRoot(name + string(filepath.Separator) + ".")
	if err != nil {
		return nil, unsafeOr(err, display)
	}
	fi, err := next.Stat(".")
	if err == nil && (!fi.IsDir() || !os.SameFile(li, fi)) {
		err = unsafef("%s changed while it was opened", display)
	}
	if err != nil {
		_ = next.Close()
		return nil, err
	}
	return next, nil
}

// WalkRoots opens each directory of rel (a relative path, "" or "." for r itself)
// below r through SubRoot. It returns the innermost root and a func that closes
// every root it opened (not r).
func WalkRoots(r *os.Root, rel string) (*os.Root, func(), error) {
	cur := r
	var opened []*os.Root
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	for _, c := range split(rel) {
		next, err := SubRoot(cur, c)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		opened = append(opened, next)
		cur = next
	}
	return cur, closeAll, nil
}

// OpenFile opens the regular file rel below r read-only, without blocking and
// without following a symlink at any component. Directories on the way are opened
// one at a time (WalkRoots); the file is checked with Lstat, opened with
// O_NONBLOCK|O_NOFOLLOW|O_NOCTTY, checked again with fstat on the descriptor, and
// must be the very file the Lstat saw. It returns the descriptor's FileInfo.
func OpenFile(r *os.Root, rel string) (*os.File, os.FileInfo, error) {
	parts := split(rel)
	if len(parts) == 0 {
		return nil, nil, unsafef("empty path")
	}
	dir, closeAll, err := WalkRoots(r, filepath.Join(parts[:len(parts)-1]...))
	if err != nil {
		return nil, nil, err
	}
	defer closeAll()
	return OpenIn(dir, parts[len(parts)-1])
}

// OpenIn is OpenFile for a name directly in dir (one path element).
func OpenIn(dir *os.Root, name string) (*os.File, os.FileInfo, error) {
	if err := checkElem(name); err != nil {
		return nil, nil, err
	}
	display := filepath.Join(dir.Name(), name)
	li, err := dir.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, unsafef("%s is not a regular file (%s)", display, li.Mode().Type())
	}
	if testHookAfterLstat != nil {
		testHookAfterLstat(display)
	}
	f, err := dir.OpenFile(name, readFlags, 0)
	if err != nil {
		return nil, nil, unsafeOr(err, display)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		return nil, nil, unsafef("%s changed while it was opened", display)
	}
	return f, fi, nil
}

// testHookAfterLstat runs between the Lstat and the open of a file; tests use it
// to swap the file as a racing job could.
var testHookAfterLstat func(display string)

// ReadFile reads the regular file rel below r. A file longer than max bytes is
// ErrUnsafe (never a silent truncation).
func ReadFile(r *os.Root, rel string, max int64) ([]byte, error) {
	f, _, err := OpenFile(r, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, unsafef("%s is longer than %d bytes", filepath.Join(r.Name(), rel), max)
	}
	return b, nil
}

func split(rel string) []string {
	var out []string
	for _, c := range strings.Split(filepath.ToSlash(rel), "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

func checkElem(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, filepath.Separator) {
		return unsafef("bad path element %q", name)
	}
	return nil
}

// unsafeOr maps the errors os.Root and the kernel give for a link or a refused
// type to ErrUnsafe and returns anything else unchanged.
func unsafeOr(err error, display string) error {
	if isRefusal(err) {
		return unsafef("%s: %v", display, err)
	}
	return err
}
