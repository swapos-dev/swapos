package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/job"
)

// workdirRecorder is the runtime's OnWorkdir hook (ADR-0014 §6). It opens the
// job's working directory once (O_DIRECTORY|O_NOFOLLOW), and everything it
// checks is read from that open handle:
//
//   - at the job's first start the directory's device and inode are recorded
//     root-side in the job store; at every later start it must be the same one;
//   - for a child submitted over the job socket (spec.InsideParent) the path the
//     kernel reports for the handle must lie inside the parent's recorded
//     directory, which is opened and compared with its record the same way.
//
// The runtime starts the agent from the returned handle, so a rename or symlink
// swap after this check cannot move the agent elsewhere. A store error is an
// error (the start is retried), never a pass.
//
// Every vet runs on the opened directory before anything is recorded or
// returned; with a job user it is jobOwnedVet (see workdirHook).
func workdirRecorder(store workdirStore, vets ...func(*claude.VerifiedDir) error) func(jobID, dir string) (*claude.VerifiedDir, error) {
	return func(id, dir string) (*claude.VerifiedDir, error) {
		ctx := context.Background()
		vd, cur, err := openVerified(dir)
		if err != nil {
			return nil, refused("working directory: %v", err)
		}
		ok := false
		defer func() {
			if !ok {
				vd.File.Close()
			}
		}()
		for _, vet := range vets {
			if err := vet(vd); err != nil {
				return nil, err
			}
		}
		switch prev, err := store.Workdir(ctx, id); {
		case errors.Is(err, job.ErrNotFound):
			if err := store.SaveWorkdir(ctx, id, cur); err != nil {
				return nil, fmt.Errorf("record working directory: %w", err)
			}
		case err != nil:
			return nil, fmt.Errorf("read working directory record: %w", err)
		case prev.Dev != cur.Dev || prev.Ino != cur.Ino || prev.Path != cur.Path:
			// The path too: the session's transcript is filed under the recorded one.
			return nil, refused("the working directory is not the one the job first started in")
		}
		spec, err := store.Spec(ctx, id)
		switch {
		case errors.Is(err, job.ErrNotFound):
			ok = true
			return vd, nil // no spec: nothing says it is confined (the runtime fails it elsewhere)
		case err != nil:
			return nil, fmt.Errorf("read job spec: %w", err)
		case !spec.InsideParent:
			ok = true
			return vd, nil // admin-submitted jobs are not confined
		}
		j, err := store.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		pw, err := store.Workdir(ctx, j.ParentID)
		if errors.Is(err, job.ErrNotFound) {
			return nil, refused("the parent job's working directory is not recorded")
		}
		if err != nil {
			return nil, fmt.Errorf("read parent working directory record: %w", err)
		}
		pvd, pcur, err := openVerified(pw.Path)
		if err != nil || pcur.Dev != pw.Dev || pcur.Ino != pw.Ino {
			if pvd != nil {
				pvd.File.Close()
			}
			return nil, refused("the parent job's working directory changed")
		}
		defer pvd.File.Close()
		if !job.WithinDir(pvd.Path, vd.Path) {
			return nil, refused("the working directory is not inside the parent job's")
		}
		ok = true
		return vd, nil
	}
}

// workdirHook is the OnWorkdir hook the daemon runs with: with a job user (iso
// is not nil) the opened directory must also pass jobOwnedVet.
func workdirHook(store workdirStore, iso *jobIsolation, log *slog.Logger) func(jobID, dir string) (*claude.VerifiedDir, error) {
	if iso == nil {
		return workdirRecorder(store)
	}
	return workdirRecorder(store, jobOwnedVet(iso.User.UID, log))
}

// workdirStore is what workdirRecorder needs of *job.Store.
type workdirStore interface {
	Workdir(ctx context.Context, id string) (job.Workdir, error)
	SaveWorkdir(ctx context.Context, id string, w job.Workdir) error
	Spec(ctx context.Context, id string) (job.RunSpec, error)
	Get(ctx context.Context, id string) (*job.Job, error)
}

// jobOwnedVet repeats the job-user ownership rule (ADR-0014 §2) on the opened
// directory. The earlier check by path is not enough: a job sharing the uid can
// re-point the path between that check and the open, and the agent, started from
// the handle, would not need search permission on the parents of whatever it
// leads to. So the handle itself must be owned by the job uid, the directory and
// git-directory check runs on the path read from the handle, and that path must
// still be the same directory afterwards.
func jobOwnedVet(uid uint32, log *slog.Logger) func(*claude.VerifiedDir) error {
	return func(vd *claude.VerifiedDir) error {
		err := func() error {
			held, err := vd.File.Stat()
			if err != nil {
				return err
			}
			if err := wantOwner(held, vd.Path, uid, "working directory"); err != nil {
				return err
			}
			if err := checkJobWorkdir(vd.Path, uid); err != nil {
				return err
			}
			now, err := os.Lstat(vd.Path)
			if err != nil {
				return err
			}
			if !os.SameFile(held, now) {
				return fmt.Errorf("working directory %s changed while it was checked", vd.Path)
			}
			return nil
		}()
		if err != nil {
			log.Warn("working directory refused", "dir", vd.Path, "job_uid", uid, "error", err)
			return refused("%v", ErrWorkdirNotJobOwned) // generic: it is shown to the submitter
		}
		return nil
	}
}

func refused(format string, a ...any) error {
	return fmt.Errorf("%w: %s", claude.ErrWorkdirRefused, fmt.Sprintf(format, a...))
}

// openVerified resolves dir, opens the result without following a final
// symlink, and returns the open handle with the path the kernel reports for it
// (read from the handle, so a swap between the resolve and the open shows up
// there) and its device and inode.
func openVerified(dir string) (*claude.VerifiedDir, job.Workdir, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, job.Workdir{}, err
	}
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, job.Workdir{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, job.Workdir{}, fmt.Errorf("stat %s: %w", real, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		f.Close()
		return nil, job.Workdir{}, fmt.Errorf("stat %s: no device and inode", real)
	}
	path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
	if err != nil || !filepath.IsAbs(path) {
		f.Close()
		return nil, job.Workdir{}, fmt.Errorf("cannot read the path of %s: %v", real, err)
	}
	return &claude.VerifiedDir{File: f, Path: path}, job.Workdir{Path: path, Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, nil
}
