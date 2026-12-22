package claude

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Files a job can write are untrusted input (ADR-0014 §2, §5). A transcript, a
// sub-agent file or a meta file may be replaced by a FIFO (a plain open would
// block the supervisor tick forever), a symlink (to a secret or a device), a
// device or an endless file.
const (
	// DefaultMaxWindow is the most of one transcript the probe reads: the last
	// 64 MiB. Older bytes are skipped (the first, partial line is dropped).
	DefaultMaxWindow int64 = 64 << 20
	// maxMetaBytes bounds agent-<id>.meta.json.
	maxMetaBytes = 64 << 10
	// maxSubagentFiles bounds how many sub-agent transcripts one job's probe follows.
	maxSubagentFiles = 256
	// idleDropTicks is how many ticks a followed agent file may stay unchanged (size
	// and mtime) before the probe lets it go to make room for others.
	idleDropTicks = 6
	// maxAgentsPerTask bounds how many agent files are followed for one Task call.
	maxAgentsPerTask = 4
	// maxParkedFiles bounds the parked agent files whose offset and progress are kept.
	maxParkedFiles = 128
	// maxSubagentScan bounds how many directory entries are examined per tick, and
	// maxSubagentIndex how many agent files are remembered (their meta mapping).
	maxSubagentScan  = 4096
	maxSubagentIndex = 2048
	// maxMetaReads bounds the meta files opened per tick, maxMetaTries how often one
	// that fails to give a tool_use id is tried again.
	maxMetaReads = 32
	maxMetaTries = 3
	// maxPending bounds the open tool calls kept per job (the main transcript's: a
	// healthy job has a handful), maxTasks its Task calls, and maxToolUseIDLen the
	// length of a tool_use id (Claude Code's are about 30 bytes). Past a bound the
	// probe records that it is degraded for the job (Probe.Degraded).
	maxPending      = 1024
	maxTasks        = 2048
	maxToolUseIDLen = 128
	// DefaultTickBudget is the transcript bytes read per job and tick by default.
	DefaultTickBudget int64 = 8 << 20
	// maxLine is the longest transcript line parsed; longer lines are skipped.
	maxLine = 1 << 20
)

// ErrNotRegular is returned for a transcript that is a FIFO, device, directory
// or symlink.
var ErrNotRegular = errors.New("claude: transcript is not a regular file")

// openUntrusted opens a job-written file read-only without blocking and without
// following a symlink in the last path element, and accepts only a regular file
// (checked with fstat on the open descriptor, so it cannot change under us).
// Parent directories are resolved by the kernel: use openUnder for a path below
// a job-writable directory.
func openUntrusted(path string) (*os.File, os.FileInfo, error) {
	if openFlags == os.O_RDONLY { // platform without O_NOFOLLOW: best effort
		if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
		}
	}
	f, err := os.OpenFile(path, openFlags, 0)
	if err != nil {
		return nil, nil, err // ELOOP for a symlink, ENOENT, ...
	}
	return regularOnly(f, path)
}

func regularOnly(f *os.File, path string) (*os.File, os.FileInfo, error) {
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s (%s)", ErrNotRegular, path, fi.Mode().Type())
	}
	return f, fi, nil
}

// underRoots opens each directory of rel (below store) as its own os.Root with
// openSubRoot, so no component can be a symlink (to anywhere) or block. It
// returns the innermost root and a close func.
func underRoots(store, rel string) (*os.Root, func(), error) {
	cur, err := os.OpenRoot(store)
	if err != nil {
		return nil, nil, err
	}
	closers := []*os.Root{cur}
	closeAll := func() {
		for _, r := range closers {
			r.Close()
		}
	}
	if rel != "." && rel != "" {
		for _, c := range strings.Split(rel, string(filepath.Separator)) {
			next, err := openSubRoot(cur, c)
			if err != nil {
				closeAll()
				return nil, nil, err
			}
			closers = append(closers, next)
			cur = next
		}
	}
	return cur, closeAll, nil
}

// openSubRoot opens the directory name (a single path element) of r as a Root
// and refuses anything that is not a real directory.
//
// Root.OpenRoot(name) alone is not enough for a job-writable name: it blocks on
// a FIFO and follows a symlink that stays inside r. The trailing "." makes it
// open name as an intermediate component, which must be a directory (a FIFO
// fails at once); comparing with the Lstat refuses a symlink, also one swapped
// in between the two calls.
func openSubRoot(r *os.Root, name string) (*os.Root, error) {
	li, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	notDir := fmt.Errorf("%w: %s is not a directory", ErrNotRegular, filepath.Join(r.Name(), name))
	if !li.IsDir() {
		return nil, notDir
	}
	next, err := r.OpenRoot(name + string(filepath.Separator) + ".")
	if err != nil {
		return nil, err
	}
	fi, err := next.Stat(".")
	if err == nil && !os.SameFile(li, fi) {
		err = notDir
	}
	if err != nil {
		next.Close()
		return nil, err
	}
	return next, nil
}

// relUnder returns path relative to store, or an error if it is not below it.
func relUnder(store, path string) (string, error) {
	rel, err := filepath.Rel(store, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("claude: %s is not below the session store", path)
	}
	return rel, nil
}

// openUnder is openUntrusted for a file below the session store: every directory
// on the way is opened through os.Root (see underRoots). os.Root follows a
// symlink that stays inside it even with O_NOFOLLOW, so the open file is also
// compared with an Lstat of its name.
func openUnder(store, path string) (*os.File, os.FileInfo, error) {
	rel, err := relUnder(store, path)
	if err != nil {
		return nil, nil, err
	}
	root, closeAll, err := underRoots(store, filepath.Dir(rel))
	if err != nil {
		return nil, nil, err
	}
	defer closeAll()
	name := filepath.Base(rel)
	li, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s (%s)", ErrNotRegular, path, li.Mode().Type())
	}
	f, err := root.OpenFile(name, openFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	f, fi, err := regularOnly(f, path)
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(li, fi) { // swapped between the Lstat and the open
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s changed while it was opened", ErrNotRegular, path)
	}
	return f, fi, nil
}

// openDir opens a job-writable directory for listing: through os.Root below the
// store when store is set, else with O_DIRECTORY|O_NOFOLLOW.
func openDir(store, path string) (*os.File, error) {
	if store == "" {
		return os.OpenFile(path, dirFlags, 0)
	}
	rel, err := relUnder(store, path)
	if err != nil {
		return nil, err
	}
	root, closeAll, err := underRoots(store, rel)
	if err != nil {
		return nil, err
	}
	defer closeAll()
	return root.Open(".")
}

// readUntrustedFile reads a small job-written file, at most max bytes (longer
// files are truncated, which makes them fail to parse).
func readUntrustedFile(open func() (*os.File, os.FileInfo, error), max int64) ([]byte, error) {
	f, _, err := open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// readLineCapped reads one line without its newline, holding at most max bytes;
// a longer line is consumed whole and reported with tooLong. At EOF it returns
// the last (unterminated) line together with io.EOF.
func readLineCapped(br *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, isPrefix, e := br.ReadLine()
		if e != nil {
			return line, tooLong, e
		}
		if !tooLong {
			if len(line)+len(chunk) > max {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if !isPrefix {
			return line, tooLong, nil
		}
	}
}
