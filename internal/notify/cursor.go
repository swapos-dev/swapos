package notify

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The cursor file holds the id of the last event delivered to this job. It lives
// in the job's own state dir, so the job can change it: the worst it can do is
// have its own notices repeated or skipped.

const maxCursorBytes = 32

// readCursor returns the stored event id. A missing file, a symlink, anything but
// a regular file, or garbage is 0.
func readCursor(path string) int64 {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow|nonBlock, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCursorBytes+1))
	if err != nil || len(b) > maxCursorBytes {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// writeCursor replaces the file atomically; the rename replaces a symlink at path
// instead of following it.
func writeCursor(path string, id int64) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // 0600, O_EXCL
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.WriteString(strconv.FormatInt(id, 10) + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
