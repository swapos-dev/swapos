package claude

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"time"
)

// VerifiedDir is a working directory the daemon has checked and holds open: File
// is the directory itself (opened O_DIRECTORY|O_NOFOLLOW and compared with the
// record), Path the path the kernel reports for it. The agent starts from File,
// so a rename or symlink swap after the check changes nothing.
type VerifiedDir struct {
	File *os.File
	Path string
}

// cwdCheckWait is how long waitCwd waits for the child to be in its directory:
// with the job-user helper the chdir happens just after the helper starts.
var cwdCheckWait = 3 * time.Second

// cwdResult is what waitCwd found out.
type cwdResult int

const (
	cwdOK        cwdResult = iota // in the directory (or already exited)
	cwdElsewhere                  // proven to run in another directory
	cwdUnknown                    // not confirmed in time, nothing proven
)

// waitCwd checks that the process's current directory is the directory open as
// f, polling until timeout. helper is the re-exec helper the process was started
// through, or "": the helper changes directory only a moment after it starts, so
// as long as the process still runs it, another cwd proves nothing (a job
// sharing the uid can stop it there). Only a process that is past the helper, or
// never had one, and is in another directory is cwdElsewhere.
func waitCwd(pid int, f *os.File, helper string, timeout time.Duration) cwdResult {
	want, err := f.Stat()
	if err != nil {
		return cwdUnknown
	}
	var helperInfo os.FileInfo
	if helper != "" {
		if helperInfo, err = os.Stat(helper); err != nil {
			return cwdUnknown
		}
	}
	proc := "/proc/" + strconv.Itoa(pid)
	deadline := time.Now().Add(timeout)
	for {
		// The executable is read before the cwd: once it is no longer the helper,
		// the chdir has happened, so a cwd read afterwards is final.
		past := helperInfo == nil
		if !past {
			exe, err := os.Stat(proc + "/exe")
			past = err == nil && !os.SameFile(helperInfo, exe)
		}
		got, err := os.Stat(proc + "/cwd")
		switch {
		case err == nil && os.SameFile(want, got):
			return cwdOK
		case errors.Is(err, fs.ErrNotExist):
			// The process has already exited (a quick job): there is no cwd to
			// compare, and it can only have run from the handle it was started with.
			return cwdOK
		}
		if time.Now().After(deadline) {
			if err == nil && past {
				return cwdElsewhere
			}
			return cwdUnknown
		}
		time.Sleep(5 * time.Millisecond)
	}
}
