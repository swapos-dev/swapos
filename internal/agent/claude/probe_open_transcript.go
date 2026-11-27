package claude

import (
	"errors"
	"os"

	"github.com/swapos-dev/swapos/internal/job"
)

// OpenTranscript opens the job's main transcript for reading and returns it with
// its Stat (the caller closes it). The daemon reads a main transcript only
// through the session store like this: the job can write the store, so no
// component below it may be a symlink, the open never blocks and only a regular
// file is accepted (ADR-0014 §2). A job without a transcript yet reports
// fs.ErrNotExist; a planted symlink, FIFO or directory is another error. The
// caller must cap what it reads.
func (r *Runtime) OpenTranscript(j *job.Job) (*os.File, os.FileInfo, error) {
	path, err := r.Transcript(j)
	if err != nil {
		return nil, nil, err
	}
	return r.openInStore(path)
}

// openInStore is openUnder for the runtime's session store. Without a store it
// fails: there is no fallback to opening the path.
func (r *Runtime) openInStore(path string) (*os.File, os.FileInfo, error) {
	if r.cfg.Store == "" {
		return nil, nil, errors.New("claude: no session store configured")
	}
	return openUnder(r.cfg.Store, path)
}
