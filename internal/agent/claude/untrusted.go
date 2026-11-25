package claude

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// openUntrustedIn opens a job-written file below root (O_NOFOLLOW, O_NONBLOCK,
// regular files only; see openUntrusted) (e.g. a per-job state
// dir the job controls): every component is resolved inside root, so a symlink
// planted in a job-writable directory can never lead out of it.
func openUntrustedIn(root, rel string) (*os.File, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return regularOrClose(f)
}

func regularOrClose(f *os.File) (*os.File, error) {
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", f.Name())
	}
	return f, nil
}

// OpenHandoff opens the handoff file of session for the probe's "handoff ready"
// check and returns it with its Stat (caller closes). With per-job state dirs
// (job_user) the file is opened through os.Root below <state root>/<job-id>, so
// a symlink the job plants in its own tree cannot redirect the daemon; the open
// is the check, there is no path handed on to be opened again. Without them
// Config.HandoffFile decides, opened without following a final symlink.
func (r *Runtime) OpenHandoff(session string) (*os.File, os.FileInfo, error) {
	if r.cfg.JobDirs == nil {
		if r.cfg.HandoffFile == nil {
			return nil, nil, errors.New("claude: no handoff location")
		}
		path, err := r.cfg.HandoffFile(session)
		if err != nil {
			return nil, nil, err
		}
		return openUntrusted(path)
	}
	r.mu.Lock()
	jobID := r.sessions[session]
	r.mu.Unlock()
	if jobID == "" {
		return nil, nil, fmt.Errorf("claude: session %q has no running job", session)
	}
	rel, err := jobHandoffRel(jobID, session)
	if err != nil {
		return nil, nil, err
	}
	f, err := openUntrustedIn(r.cfg.JobDirs.StateRoot, rel)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// jobHandoffRel is <job-id>/handoff/<session>.md, the layout ctxguard.HandoffPath
// gives below SWAPOS_STATE_DIR (a test in the daemon package keeps them equal).
func jobHandoffRel(jobID, session string) (string, error) {
	if err := checkID("job id", jobID); err != nil {
		return "", err
	}
	if err := checkID("session", session); err != nil {
		return "", err
	}
	return filepath.Join(jobID, "handoff", session+".md"), nil
}
