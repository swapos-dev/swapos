//go:build unix

package policy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// checkTrustedDir verifies the job-mode system policy directory (ADR-0014 §4):
// it is owned by trustedUID, not writable by group or others, is not a symlink,
// and neither is any ancestor writable by someone else (a sticky directory such
// as /tmp is accepted). A missing directory is fine (no rules there).
func checkTrustedDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("policy dir %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("policy dir %s: not trusted in job mode (symlink or not a directory)", dir)
	}
	if err := ownedAndClosed(dir, fi, false); err != nil {
		return err
	}
	return checkAncestors(dir)
}

// checkAncestors requires every parent of path to be owned by trustedUID (or
// root) and closed to others (sticky accepted).
func checkAncestors(path string) error {
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		pi, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("policy dir %s: %w", p, err)
		}
		if err := ownedAndClosed(p, pi, true); err != nil {
			return err
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// checkTrustedFile applies the same rule to one policy file (no symlinks).
func checkTrustedFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("policy file %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("policy file %s: not trusted in job mode (not a regular file)", path)
	}
	return ownedAndClosed(path, fi, false)
}

// markerState reads the uid marker file at path. trusted is false when the file
// is missing, untrusted (owner, mode, symlink, ancestors) or unreadable; listed
// says whether uid is on a trusted marker.
func markerState(path string, uid int) (listed, trusted bool) {
	if checkTrustedFile(path) != nil || checkAncestors(path) != nil {
		return false, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return false, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && n == uid {
			return true, true
		}
	}
	return false, true
}

// maxJobHomeFile bounds the recorded path.
const maxJobHomeFile = 4096

// registeredJobHome returns the HOME the daemon recorded for the job this process
// runs in (JobHomeDir/<job-id>, the id taken from the process's cgroup). The
// directory and the file must be trusted exactly like the job-mode policy files:
// owned by trustedUID, closed to group and others, not a symlink, trusted
// ancestors. The path must be absolute and clean. Anything else is "not found":
// the caller falls back to the passwd home, never to the environment.
func registeredJobHome() (string, bool) {
	id := jobIDFromCgroup()
	if id == "" {
		return "", false
	}
	if fi, err := os.Lstat(JobHomeDir); err != nil || checkTrustedDir(JobHomeDir) != nil || !fi.IsDir() {
		return "", false
	}
	p := filepath.Join(JobHomeDir, id)
	if checkTrustedFile(p) != nil {
		return "", false
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxJobHomeFile+1))
	if err != nil || len(b) > maxJobHomeFile {
		return "", false
	}
	home := strings.TrimSpace(string(b))
	if home == "" || !filepath.IsAbs(home) || filepath.Clean(home) != home || strings.ContainsRune(home, 0) {
		return "", false
	}
	return home, true
}

func ownedAndClosed(path string, fi os.FileInfo, ancestor bool) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("policy path %s: cannot read its owner", path)
	}
	// Ancestors may be owned by root even when trustedUID is another uid (tests).
	if st.Uid != trustedUID && !(ancestor && st.Uid == 0) {
		return fmt.Errorf("policy path %s: owned by uid %d, job mode needs uid %d (a job could rewrite it)", path, st.Uid, trustedUID)
	}
	if fi.Mode().Perm()&0o022 != 0 && !(ancestor && fi.Mode()&os.ModeSticky != 0) {
		return fmt.Errorf("policy path %s: mode %v is writable by group or others; job mode needs it closed", path, fi.Mode().Perm())
	}
	return nil
}
