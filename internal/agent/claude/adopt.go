package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

var (
	// ErrExitUnknown is the result of waiting for an adopted process: it is not a
	// child of this daemon, so its exit status cannot be read.
	ErrExitUnknown = errors.New("claude: adopted process exited, exit status unknown")
	// ErrNoAgent means the job cgroup has processes but none of them is the agent.
	ErrNoAgent = errors.New("claude: no agent among the processes left in the job cgroup")
	// ErrAmbiguous means several processes of the job cgroup look like the agent.
	ErrAmbiguous = errors.New("claude: several processes in the job cgroup match the agent")
)

// Attacher takes a handle on a running process the runtime did not start.
type Attacher interface {
	Attach(pid int) (AttachedProc, error)
}

// AttachedProc is such a handle. Wait blocks until the process is gone and returns
// ErrExitUnknown (or the status, if the implementation knows it).
type AttachedProc interface {
	Process
	// Exited reports whether the process has terminated.
	Exited() bool
	// Close releases the handle of a process that is not waited for.
	Close() error
}

const (
	maxCmdline    = 1 << 20   // bytes of /proc/<pid>/cmdline read
	maxExitTail   = 256 << 10 // bytes read from the end of stdout.jsonl
	maxAdoptProcs = 4096      // cgroup.procs entries examined
	maxEnviron    = 1 << 20   // bytes of the agent's environment read
	maxRunRecord  = 4 << 10   // bytes of the run offset record read
)

// Adopt takes over the agent of a job that kept running while the daemon was down.
//
// With cgroups on, it reads the job cgroup's cgroup.procs and looks for the agent:
// the process whose executable is the configured claude binary (or whose script
// argument is, for an interpreter start) and whose command line carries
// `--session-id <session>` or `--resume <session>`. Exactly one match is adopted:
// the runtime takes a pidfd for it, the session flock and the account lease again,
// and registers it so Alive, Stop, Exit and Stats work as for a process it started.
// An empty cgroup (or none) returns false with no error. Processes but no match,
// an ambiguous match or any failure returns false with an error; the caller must
// then kill the job's cgroup and restart it. A job this runtime already tracks
// returns an error wrapping supervisor.ErrTracked. A lease taken here stays with
// the job until its cgroup is empty.
//
// Everything read from /proc is untrusted (job-owned processes may set their own
// argv): it is only compared, never interpreted. The worst a forged command line
// does is make a job adopt itself; the cgroup still holds its whole tree.
//
// The stdout/stderr logs need nothing: the agent keeps writing to its inherited
// descriptors, and the runtime opens the log files with O_APPEND and never
// truncates them.
func (r *Runtime) Adopt(ctx context.Context, j *job.Job) (adopted bool, err error) {
	c := r.cfg
	if c.Specs == nil || c.Cgroups == nil || c.Store == "" || c.Logs == "" {
		return false, errors.New("claude: runtime config incomplete (Specs, Cgroups, Store, Logs)")
	}
	if err := checkID("job id", j.ID); err != nil {
		return false, err
	}
	session := j.Session
	if session == "" {
		return false, nil // nothing to match
	}
	if err := checkID("session", session); err != nil {
		return false, err
	}
	if c.Acquire != nil && j.Account == "" {
		return false, errors.New("claude: cannot adopt a job without an account")
	}

	r.mu.Lock()
	if r.jobs[j.ID].running() {
		r.mu.Unlock()
		return false, fmt.Errorf("%w: %w", ErrBusy, supervisor.ErrTracked)
	}
	if r.sessions[session] != "" {
		r.mu.Unlock()
		return false, ErrBusy
	}
	r.sessions[session] = j.ID
	r.mu.Unlock()
	defer func() {
		if !adopted {
			r.unregister(session)
		}
	}()

	// The session lock comes first: when someone else holds it (a second daemon),
	// the job is theirs, and nothing about it is touched.
	lockDir, _, err := r.lockSetup()
	if err != nil {
		return false, err
	}
	fl, err := acquireFileLock(lockDir, session)
	if errors.Is(err, ErrBusy) {
		return false, heldElsewhere(j.ID)
	}
	if err != nil {
		return false, fmt.Errorf("claude: session lock of job %s: %w", j.ID, err)
	}
	defer func() {
		if !adopted {
			fl.release()
		}
	}()

	cg, err := r.group(j.ID)
	if err != nil {
		return false, err
	}
	populated, err := cg.Populated()
	if err != nil {
		return false, err
	}
	if !populated {
		return false, nil // nothing is left of the job (always so without cgroups)
	}
	want := ""
	if c.Accounts != nil {
		want = c.Accounts.ConfigDir(j.Account)
	}
	if c.Acquire != nil {
		// Hold the run copy before looking for the agent: from here on, whatever
		// goes wrong, it is kept until the job's cgroup is empty.
		dir, err := r.takeLease(ctx, j.ID, j.Account)
		if err != nil {
			return false, err
		}
		want = dir
		defer func() {
			r.leaseSettled(j.ID)
			r.maybeRelease(j.ID, nil) // a populated cgroup keeps the lease
		}()
	}
	proc, err := r.findAgent(ctx, cg, session)
	if err != nil {
		return false, err
	}
	if proc == nil {
		return false, ErrNoAgent
	}
	defer func() {
		if !adopted {
			_ = proc.Close()
		}
	}()
	// Results of this run start where its output began (or, unknown, now).
	logFrom := r.runOffset(j.ID, session)
	// The stored account is only a record: make sure the live agent really runs on
	// this account's config dir (compare-only, bounded read of its environment).
	if err := r.checkConfigDir(ctx, proc.PID(), want); err != nil {
		return false, err
	}

	e := &jobEntry{cg: cg, proc: proc, session: session, flock: fl, started: c.Clock.Now(), done: make(chan struct{}), adopted: true}
	r.mu.Lock()
	r.jobs[j.ID] = e
	r.mu.Unlock()
	go func() {
		werr := proc.Wait()
		if errors.Is(werr, ErrExitUnknown) {
			werr = r.adoptedExit(j.ID, logFrom)
		}
		e.exitErr = werr
		fl.release()
		r.unregister(session)
		close(e.done)
		r.maybeRelease(j.ID, e) // the agent is gone; its tools may not be
	}()
	return true, nil
}

// bounded runs f and gives up after d (or when ctx ends): reading /proc of a
// hostile process can block in the kernel for as long as that process likes, and
// Reconcile runs synchronously at daemon start. A result that arrives late is
// handed to discard.
func bounded[T any](ctx context.Context, d time.Duration, f func() T, discard func(T)) (T, error) {
	ch := make(chan T, 1)
	go func() { ch <- f() }()
	t := time.NewTimer(d)
	defer t.Stop()
	var err error
	select {
	case v := <-ch:
		return v, nil
	case <-t.C:
		err = fmt.Errorf("claude: reading /proc took longer than %s", d)
	case <-ctx.Done():
		err = ctx.Err()
	}
	go func() { discard(<-ch) }()
	var zero T
	return zero, err
}

func (r *Runtime) adoptTimeout() time.Duration {
	if r.cfg.AdoptTimeout > 0 {
		return r.cfg.AdoptTimeout
	}
	return 5 * time.Second
}

type agentResult struct {
	p   AttachedProc
	err error
}

// findAgent returns a handle on the single process of cg that is the agent of
// session, nil when there is none, ErrAmbiguous when there are several. It gives
// up after the adopt timeout.
func (r *Runtime) findAgent(ctx context.Context, cg Cgroup, session string) (AttachedProc, error) {
	res, err := bounded(ctx, r.adoptTimeout(),
		func() agentResult { p, err := r.scanAgent(ctx, cg, session); return agentResult{p, err} },
		func(a agentResult) {
			if a.p != nil {
				_ = a.p.Close()
			}
		})
	if err != nil {
		return nil, err
	}
	return res.p, res.err
}

func (r *Runtime) scanAgent(ctx context.Context, cg Cgroup, session string) (AttachedProc, error) {
	pids, err := cg.Procs()
	if err != nil || len(pids) == 0 {
		return nil, err
	}
	if len(pids) > maxAdoptProcs {
		return nil, fmt.Errorf("claude: %d processes in the job cgroup, not looking for the agent", len(pids))
	}
	att := r.cfg.Attacher
	want := r.binaryPaths()
	var found AttachedProc
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			if found != nil {
				_ = found.Close()
			}
			return nil, err
		}
		if !r.isAgent(pid, session, want) {
			continue
		}
		// Hold the process first, then look again: the handle pins this process, so
		// a match that survives is not a recycled pid. A process that has exited
		// since (a zombie) is not an agent any more, and one that is not (still) in
		// this job's cgroup is not this job's agent (a recycled pid that a process of
		// another job took, ADR-0014 §6).
		p, err := att.Attach(pid)
		if err != nil {
			continue
		}
		if !r.isAgent(pid, session, want) || p.Exited() || !r.inCgroup(cg, pid) {
			_ = p.Close()
			continue
		}
		if found != nil {
			_ = p.Close()
			_ = found.Close()
			return nil, ErrAmbiguous
		}
		found = p
	}
	return found, nil
}

// inCgroup reports whether pid is (still) listed in cg's cgroup.procs.
func (r *Runtime) inCgroup(cg Cgroup, pid int) bool {
	pids, err := cg.Procs()
	if err != nil {
		return false
	}
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}

// runOffsetFile records, in the job's daemon-owned log directory, where the
// output of the latest run begins in stdout.jsonl.
const runOffsetFile = "run-offset.json"

type runOffsetRecord struct {
	Session string `json:"session"`
	Offset  int64  `json:"offset"`
}

// saveRunOffset writes the record before the agent of session is started. A
// failure leaves no older record behind, or is an error.
func (r *Runtime) saveRunOffset(jobID, session string, stdout *os.File) error {
	fi, err := stdout.Stat()
	if err != nil {
		return err
	}
	b, err := json.Marshal(runOffsetRecord{Session: session, Offset: fi.Size()})
	if err != nil {
		return err
	}
	path := filepath.Join(r.cfg.Logs, jobID, runOffsetFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// runOffset returns where the current run's output begins: the recorded offset of
// session, so a result written while the daemon was down counts. Without a usable
// record it is the current size of the log.
func (r *Runtime) runOffset(jobID, session string) int64 {
	size := r.stdoutSize(jobID)
	f, _, err := openUntrusted(filepath.Join(r.cfg.Logs, jobID, runOffsetFile))
	if err != nil {
		return size
	}
	defer f.Close()
	var rec runOffsetRecord
	if json.NewDecoder(io.LimitReader(f, maxRunRecord)).Decode(&rec) != nil ||
		rec.Session != session || rec.Offset < 0 || rec.Offset > size {
		return size
	}
	return rec.Offset
}

// stdoutSize is the current size of the job's stdout log (0 when absent); when it
// cannot be read, no result line will be believed.
func (r *Runtime) stdoutSize(jobID string) int64 {
	f, fi, err := openUntrusted(filepath.Join(r.cfg.Logs, jobID, "stdout.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		return math.MaxInt64
	}
	_ = f.Close()
	return fi.Size()
}

// checkConfigDir compares CLAUDE_CONFIG_DIR in the environment of pid with want.
// The environment is job-controlled and the read may block, so it is capped and
// time-bounded, and its content is only compared. An empty want, an unreadable
// environment, a missing or a differing value is a mismatch.
func (r *Runtime) checkConfigDir(ctx context.Context, pid int, want string) error {
	if want == "" {
		return errors.New("claude: no expected config dir to check the agent against")
	}
	ok, err := bounded(ctx, r.adoptTimeout(), func() bool {
		f, _, err := openUntrusted(filepath.Join(r.procDir(pid), "environ"))
		if err != nil {
			return false
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxEnviron))
		if err != nil {
			return false
		}
		seen := false
		for _, kv := range strings.Split(string(b), "\x00") {
			if v, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
				if filepath.Clean(v) != filepath.Clean(want) {
					return false
				}
				seen = true
			}
		}
		return seen
	}, func(bool) {})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("claude: the running agent does not use the job's account config dir")
	}
	return nil
}

// binaryPaths returns the real paths the configured claude binary may have.
func (r *Runtime) binaryPaths() []string {
	b := r.cfg.Binary
	if !filepath.IsAbs(b) {
		p, err := exec.LookPath(b)
		if err != nil {
			return nil
		}
		b = p
	}
	out := []string{filepath.Clean(b)}
	if rp, err := filepath.EvalSymlinks(b); err == nil && rp != out[0] {
		out = append(out, rp)
	}
	return out
}

func (r *Runtime) procDir(pid int) string {
	root := r.cfg.ProcRoot
	if root == "" {
		root = "/proc"
	}
	return filepath.Join(root, strconv.Itoa(pid))
}

// isAgent reports whether process pid looks like the agent of session. Every
// input is untrusted and only compared.
func (r *Runtime) isAgent(pid int, session string, binaries []string) bool {
	if len(binaries) == 0 {
		return false
	}
	dir := r.procDir(pid)
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return false // a zombie, a kernel thread or gone
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	f, _, err := openUntrusted(filepath.Join(dir, "cmdline"))
	if err != nil {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCmdline))
	_ = f.Close()
	if err != nil {
		return false
	}
	argv := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	if !hasSessionArg(argv, session) {
		return false
	}
	if !isBinary(exe, binaries) && !(len(argv) > 1 && isBinary(argv[1], binaries)) {
		return false // neither the binary nor an interpreter running it
	}
	if u := r.cfg.JobUser; u != nil {
		fi, err := os.Lstat(dir)
		if err != nil {
			return false
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != u.UID {
			return false
		}
	}
	return true
}

// isBinary reports whether path (made real) is one of binaries.
func isBinary(path string, binaries []string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	path = filepath.Clean(path)
	if rp, err := filepath.EvalSymlinks(path); err == nil {
		path = rp
	}
	for _, b := range binaries {
		if path == b {
			return true
		}
	}
	return false
}

// hasSessionArg reports whether argv has `--session-id <session>` or
// `--resume <session>` before the `--` that ends the flags (the prompt after it is
// job input).
func hasSessionArg(argv []string, session string) bool {
	for i, a := range argv {
		if a == "--" {
			return false
		}
		if (a == "--session-id" || a == "--resume") && i+1 < len(argv) && argv[i+1] == session {
			return true
		}
	}
	return false
}

// adoptedExit decides the exit status of an adopted process, which cannot be
// waited for. A run that ended well leaves stream-json's success result as the
// last line of stdout.jsonl (the daemon-owned log the agent writes through its
// inherited descriptor); then the exit counts as status 0. Anything else
// (no result line, an error result, a log that cannot be read) stays unknown and
// is handled as a crash: the job is resumed, at most MaxRestarts times.
//
// Only a result line that starts at or after from (where this run's output begins,
// see runOffset) counts: the log is append-only across runs, so an earlier run's
// success line must never be read as the end of this one.
func (r *Runtime) adoptedExit(jobID string, from int64) error {
	f, fi, err := openUntrusted(filepath.Join(r.cfg.Logs, jobID, "stdout.jsonl"))
	if err != nil {
		return ErrExitUnknown
	}
	defer f.Close()
	off := fi.Size() - maxExitTail
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return ErrExitUnknown
	}
	if len(buf) == 0 || buf[len(buf)-1] != '\n' {
		return ErrExitUnknown // an unfinished last line
	}
	line := strings.TrimRight(string(buf), "\n")
	start := off
	if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		line, start = line[i+1:], off+int64(i)+1
	} else if off > 0 {
		return ErrExitUnknown // the last line is longer than the window
	}
	if start < from {
		return ErrExitUnknown // written by an earlier run
	}
	var res struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		IsError bool   `json:"is_error"`
	}
	if json.Unmarshal([]byte(line), &res) == nil && res.Type == "result" && res.Subtype == "success" && !res.IsError {
		return nil
	}
	return ErrExitUnknown
}
