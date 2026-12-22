package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/swapos-dev/swapos/internal/safeopen"
)

const maxGitFile = 4096 // bytes read from a `.git` file or `commondir`

// checkJobWorkdir is the submit-time check of ADR-0014 §2: with a job user, the
// working directory (symlinks resolved) and the git directories behind it must
// be owned by the job uid, or the job could not write its own project. It never
// runs git: it reads `.git` and `commondir` itself.
func checkJobWorkdir(dir string, uid uint32) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("working directory %s: %w", dir, err)
	}
	fi, err := os.Lstat(real)
	if err != nil {
		return fmt.Errorf("working directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("working directory %s is not a directory", dir)
	}
	if err := wantOwner(fi, real, uid, "working directory"); err != nil {
		return err
	}
	gitPaths, err := gitDirsOf(real)
	if err != nil {
		return err
	}
	for _, g := range gitPaths {
		gfi, err := os.Lstat(g)
		if err != nil {
			return fmt.Errorf("git directory %s: %w", g, err)
		}
		if err := wantOwner(gfi, g, uid, "git directory"); err != nil {
			return err
		}
	}
	return nil
}

func wantOwner(fi fs.FileInfo, path string, uid uint32, what string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s %s: cannot read the owner", what, path)
	}
	if st.Uid != uid {
		return fmt.Errorf("%s %s is owned by uid %d but jobs run as uid %d (job_user): "+
			"chown -R it to the job user first", what, path, st.Uid, uid)
	}
	return nil
}

// gitDirsOf finds the repository containing dir the way git does (nearest
// `.git` upwards) and returns the paths whose ownership matters: the `.git`
// entry, the git dir it points at, and the common dir of a linked worktree.
// No repository is not an error.
func gitDirsOf(dir string) ([]string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		dotgit := filepath.Join(d, ".git")
		fi, err := os.Lstat(dotgit)
		switch {
		case err == nil:
			return resolveGit(d, dotgit, fi)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s: %w", dotgit, err)
		}
		if d == filepath.Dir(d) {
			return nil, nil
		}
	}
}

func resolveGit(parent, dotgit string, fi fs.FileInfo) ([]string, error) {
	out := []string{dotgit}
	gitdir := dotgit
	if fi.Mode()&fs.ModeSymlink != 0 || fi.Mode().IsRegular() {
		if fi.Mode().IsRegular() { // `gitdir: <path>` of a linked worktree or submodule
			b, err := readSmall(dotgit)
			if err != nil {
				return nil, err
			}
			rest, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
			if !ok {
				return nil, fmt.Errorf("%s is not a gitdir file", dotgit)
			}
			gitdir = relTo(parent, strings.TrimSpace(rest))
		}
		real, err := filepath.EvalSymlinks(gitdir)
		if err != nil {
			return nil, fmt.Errorf("git directory of %s: %w", dotgit, err)
		}
		gitdir = real
		out = append(out, gitdir)
	}
	if b, err := readSmall(filepath.Join(gitdir, "commondir")); err == nil {
		common, err := filepath.EvalSymlinks(relTo(gitdir, strings.TrimSpace(string(b))))
		if err != nil {
			return nil, fmt.Errorf("git common dir of %s: %w", gitdir, err)
		}
		out = append(out, common)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

func relTo(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// readSmall reads a small regular file the job may have written. The directory
// holding it is opened as a root and the file through safeopen: no symlink (also
// not one that stays inside the directory), no FIFO wait, and a file over
// maxGitFile bytes is an error rather than a silent truncation.
func readSmall(path string) ([]byte, error) {
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return safeopen.ReadFile(r, filepath.Base(path), maxGitFile)
}

// ErrWorkdirNotJobOwned is the only thing a caller learns about a refused working
// directory: it is shown to the submitter (and stored as a job's failure reason),
// so it names no path, uid or file layout. The detail goes to the daemon log.
var ErrWorkdirNotJobOwned = errors.New("workdir must be owned by the job user")

// workdirChecker returns the check used at submit and at every start: it logs
// the detail of a failure and returns the generic error.
func workdirChecker(uid uint32, log *slog.Logger) func(dir string) error {
	return func(dir string) error {
		if err := checkJobWorkdir(dir, uid); err != nil {
			log.Warn("working directory refused", "dir", dir, "job_uid", uid, "error", err)
			return ErrWorkdirNotJobOwned
		}
		return nil
	}
}
