package claude

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// JobDirs manages the per-job HOME and state directories (ADR-0014 §2):
// <HomeRoot>/<job-id> and <StateRoot>/<job-id>, mode 0700, owned by the job user.
//
// The two roots are owned by the daemon and not writable by the job user, but
// everything below <root>/<job-id> is job-controlled. All operations therefore
// go through os.Root (openat-style, never following a symlink out of the root):
// the entry is created root-owned, chowned by handle, and removed recursively
// without following links.
type JobDirs struct {
	HomeRoot  string
	StateRoot string
	UID, GID  int
	// Registry, when set, is a root-owned directory that the job user cannot write
	// (policy.JobHomeDir in the daemon). Ensure records the job's HOME in
	// <Registry>/<job-id> (mode 0644, root-owned) and Remove deletes it. The policy
	// hook of a job reads it, found through the job's cgroup, so "~" in a policy
	// rule means the job's HOME and the job cannot move it: HOME in a job's own
	// environment is job-controlled (SWAPOS-75).
	Registry string
}

// Ensure creates the job's HOME and state directories if they are missing and
// returns their paths. It is idempotent: a restarted job keeps its HOME until it
// reaches a terminal state.
func (d *JobDirs) Ensure(jobID string) (home, state string, err error) {
	if err := checkID("job id", jobID); err != nil {
		return "", "", err
	}
	if err := d.ensureIn(d.HomeRoot, jobID); err != nil {
		return "", "", fmt.Errorf("claude: job home: %w", err)
	}
	if err := d.ensureIn(d.StateRoot, jobID); err != nil {
		return "", "", fmt.Errorf("claude: job state dir: %w", err)
	}
	// Clean paths: a trailing slash in a root must not make the recorded HOME one the
	// policy hook refuses.
	home = filepath.Join(d.HomeRoot, jobID)
	if err := d.register(jobID, home); err != nil {
		return "", "", fmt.Errorf("claude: record the job home: %w", err)
	}
	return home, filepath.Join(d.StateRoot, jobID), nil
}

const registryTmpPrefix = ".tmp-"

// register writes <Registry>/<job-id> with the job's HOME, atomically (a temp file
// in the registry, then rename), through a root on the registry directory.
func (d *JobDirs) register(jobID, home string) error {
	if d.Registry == "" {
		return nil
	}
	root, err := os.OpenRoot(d.Registry)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := registryTmpPrefix + jobID
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(home + "\n")
	if werr == nil {
		werr = f.Chmod(0o644) // not subject to the umask
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(tmp)
		return werr
	}
	if err := root.Rename(tmp, jobID); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// unregister deletes <Registry>/<job-id>; a missing one is fine.
func (d *JobDirs) unregister(jobID string) error {
	if d.Registry == "" {
		return nil
	}
	root, err := os.OpenRoot(d.Registry)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(jobID); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d *JobDirs) ensureIn(rootPath, id string) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	fi, err := root.Lstat(id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !fi.IsDir():
		// Not something this daemon made (the root is not job-writable): replace it.
		if err := root.RemoveAll(id); err != nil {
			return err
		}
	}
	if err := root.Mkdir(id, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	// The directory is root-owned and 0700 until here, so nobody else could enter
	// it. Chown by handle-relative name; Lchown never follows a final symlink.
	return root.Lchown(id, d.UID, d.GID)
}

// Remove deletes the job's HOME and state directories. Symlinks inside them are
// removed, never followed.
func (d *JobDirs) Remove(jobID string) error {
	if err := checkID("job id", jobID); err != nil {
		return err
	}
	return errors.Join(removeIn(d.HomeRoot, jobID), removeIn(d.StateRoot, jobID), d.unregister(jobID))
}

func removeIn(rootPath, id string) error {
	root, err := os.OpenRoot(rootPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.RemoveAll(id); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s/%s: %w", rootPath, id, err)
	}
	return nil
}

// Gone reports whether neither the HOME nor the state directory of the job
// exists. Anything that cannot be told (an invalid id, a stat error) is not
// "gone".
func (d *JobDirs) Gone(jobID string) (bool, error) {
	if err := checkID("job id", jobID); err != nil {
		return false, err
	}
	for _, p := range []string{d.HomeRoot, d.StateRoot} {
		switch _, err := os.Lstat(p + "/" + jobID); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return false, err
		default:
			return false, nil
		}
	}
	return true, nil
}

// IDs lists the job ids that have a directory under either root.
func (d *JobDirs) IDs() ([]string, error) {
	seen := map[string]bool{}
	roots := []string{d.HomeRoot, d.StateRoot}
	if d.Registry != "" {
		roots = append(roots, d.Registry) // an entry whose job is gone is swept as well
	}
	for _, p := range roots {
		ents, err := os.ReadDir(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			seen[e.Name()] = true
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// SweepHooks let the caller act around the removal of one job's directories:
// Before runs while they still exist (it may run again after a failed removal),
// Removed after both are gone.
type SweepHooks struct {
	Before  func(jobID string)
	Removed func(jobID string)
}

// Sweep removes the directories of every job for which keep returns false:
// finished jobs and leftovers of jobs the store does not know. It returns the
// ids it removed. A name that is not a valid job id is left alone.
func (d *JobDirs) Sweep(keep func(jobID string) bool, hooks ...SweepHooks) ([]string, error) {
	var h SweepHooks
	if len(hooks) > 0 {
		h = hooks[0]
	}
	ids, err := d.IDs()
	if err != nil {
		return nil, err
	}
	var (
		removed []string
		errs    []error
	)
	for _, id := range ids {
		if checkID("job id", id) != nil || keep(id) {
			continue
		}
		if h.Before != nil {
			h.Before(id)
		}
		if err := d.Remove(id); err != nil {
			errs = append(errs, err)
			continue
		}
		if h.Removed != nil {
			h.Removed(id)
		}
		removed = append(removed, id)
	}
	if err := d.sweepRegistryTmp(keep); err != nil {
		errs = append(errs, err)
	}
	return removed, errors.Join(errs...)
}

// sweepRegistryTmp removes the temp files a register that was cut short left in the
// registry (.tmp-<job-id>) for jobs that are not kept. Only regular files are
// removed: a link or a directory by that name is not ours and is left alone.
func (d *JobDirs) sweepRegistryTmp(keep func(jobID string) bool) error {
	if d.Registry == "" {
		return nil
	}
	root, err := os.OpenRoot(d.Registry)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	ents, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		id, ok := strings.CutPrefix(e.Name(), registryTmpPrefix)
		if !ok || checkID("job id", id) != nil || keep(id) {
			continue
		}
		if fi, err := root.Lstat(e.Name()); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if err := root.Remove(e.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
