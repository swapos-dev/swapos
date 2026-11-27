package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/swapos-dev/swapos/internal/cgroup"
)

// Cgroup is the per-job process container the runtime needs (internal/cgroup.Group
// satisfies it).
type Cgroup interface {
	// OpenDir returns the group directory for CgroupFD, or nil to start without one.
	// The caller closes it after the child has started.
	OpenDir() (*os.File, error)
	AddProc(pid int) error
	Kill() error
	WaitEmpty(ctx context.Context) error
	Populated() (bool, error)
	// Procs lists the pids directly in the group (cgroup.procs); empty without cgroups.
	Procs() ([]int, error)
	Stats() (cpuUsec, ioBytes uint64, err error)
	Remove() error
}

// CgroupFactory creates (or reuses) the group of a job. It must be idempotent:
// Restart after a daemon restart calls it for a group that already exists.
type CgroupFactory interface {
	Create(name string, lim cgroup.Limits) (Cgroup, error)
	// Lookup returns the group of a job only if it already exists.
	Lookup(name string) (Cgroup, bool, error)
}

// ManagerCgroups adapts a real *cgroup.Manager.
type ManagerCgroups struct{ M *cgroup.Manager }

// Create implements CgroupFactory.
func (f ManagerCgroups) Create(name string, lim cgroup.Limits) (Cgroup, error) {
	g, err := f.M.Create(name, lim)
	if err != nil {
		return nil, err
	}
	return g, nil
}

// Lookup implements CgroupFactory.
func (f ManagerCgroups) Lookup(name string) (Cgroup, bool, error) {
	g, ok, err := f.M.Lookup(name)
	if err != nil || !ok {
		return nil, false, err
	}
	return g, true, nil
}

// ErrNoStats means a job's CPU and I/O use cannot be measured.
var ErrNoStats = errors.New("claude: no CPU or I/O statistics without a cgroup")

// NoopCgroups starts processes without any cgroup. For tests and hosts without a
// delegated cgroup; Kill does nothing (the runtime then kills the agent, and with
// it its process group), so it gives no tree-kill guarantee.
type NoopCgroups struct{}

// Create implements CgroupFactory.
func (NoopCgroups) Create(string, cgroup.Limits) (Cgroup, error) { return noopGroup{}, nil }

// Lookup implements CgroupFactory: without cgroups there is never a group.
func (NoopCgroups) Lookup(string) (Cgroup, bool, error) { return nil, false, nil }

type noopGroup struct{}

func (noopGroup) OpenDir() (*os.File, error)      { return nil, nil }
func (noopGroup) AddProc(int) error               { return nil }
func (noopGroup) Kill() error                     { return nil }
func (noopGroup) WaitEmpty(context.Context) error { return nil }
func (noopGroup) Populated() (bool, error)        { return false, nil }
func (noopGroup) Procs() ([]int, error)           { return nil, nil }
func (noopGroup) Stats() (uint64, uint64, error)  { return 0, 0, ErrNoStats }
func (noopGroup) Remove() error                   { return nil }

// ProcSpec is one process to start.
type ProcSpec struct {
	Args      []string // full argv, Args[0] is the binary
	Dir       string
	Env       []string
	Stdout    *os.File
	Stderr    *os.File
	CgroupDir *os.File // start directly inside this cgroup when non-nil
	// KillGroup makes Wait kill what is left of the process group when the process
	// ends, before it is reaped (so its pid cannot belong to anyone else yet).
	KillGroup bool
	// DirFile, when non-nil, is the verified working directory, open. The process
	// starts in that directory itself, not in whatever Dir now names: via
	// /proc/self/fd/N, or with a job user through the helper's --chdir-fd.
	DirFile *os.File

	// Credential, when non-nil, starts the process as that uid/gid with no
	// supplementary groups and no_new_privs, through the re-exec helper
	// `<ExecHelper> __exec -- <Args>` (ADR-0014 §1). It requires CgroupDir and
	// never falls back to a start outside the cgroup. Args[0] must be absolute.
	Credential *syscall.Credential
	ExecHelper string
}

// helper is the re-exec helper the process is started through, "" without one.
func (s ProcSpec) helper() string {
	if s.Credential == nil {
		return ""
	}
	return s.ExecHelper
}

// Process is a started process.
type Process interface {
	PID() int
	Wait() error
	Signal(os.Signal) error
	// InCgroup reports whether it was started inside CgroupDir. When false the
	// runtime moves it with AddProc.
	InCgroup() bool
}

// Starter starts processes. The default uses os/exec.
type Starter interface {
	Start(ProcSpec) (Process, error)
}

// ExecStarter is the os/exec Starter. With a CgroupDir it uses
// SysProcAttr.CgroupFD (clone3 CLONE_INTO_CGROUP, Linux 5.7+) so no child can
// escape before being moved; if the kernel refuses, it starts normally and
// reports InCgroup() == false.
type ExecStarter struct{}

type execProc struct {
	cmd       *exec.Cmd
	inCgroup  bool
	killGroup bool
}

func (p *execProc) PID() int                 { return p.cmd.Process.Pid }
func (p *execProc) Signal(s os.Signal) error { return p.cmd.Process.Signal(s) }
func (p *execProc) InCgroup() bool           { return p.inCgroup }

// Wait waits for the process and reaps it. It is the only place that does.
func (p *execProc) Wait() error {
	if p.killGroup {
		// Setsid made the process the leader of its own group: pgid == pid.
		if pid := p.cmd.Process.Pid; waitUnreaped(pid) == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	return p.cmd.Wait()
}

func newCmd(s ProcSpec, withCgroup bool) *exec.Cmd {
	var cmd *exec.Cmd
	if s.Credential != nil {
		pre := []string{ExecHelperCommand}
		if s.DirFile != nil {
			// The helper runs as the job user, which may not read /proc/self of a
			// process that was root a moment ago: it gets the directory as fd 3.
			pre = append(pre, "--chdir-fd", "3")
		}
		cmd = exec.Command(s.ExecHelper, append(append(pre, "--"), s.Args...)...)
	} else {
		cmd = exec.Command(s.Args[0], s.Args[1:]...)
	}
	cmd.Dir, cmd.Env = s.Dir, s.Env
	if s.DirFile != nil {
		if s.Credential != nil {
			cmd.Dir, cmd.ExtraFiles = "", []*os.File{s.DirFile}
		} else {
			cmd.Dir = "/proc/self/fd/" + strconv.Itoa(int(s.DirFile.Fd()))
		}
	}
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: s.Credential}
	if withCgroup {
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(s.CgroupDir.Fd())
	}
	return cmd
}

// Start implements Starter.
func (ExecStarter) Start(s ProcSpec) (Process, error) {
	if len(s.Args) == 0 {
		return nil, errors.New("claude: empty argv")
	}
	if s.Credential != nil {
		// A job user never runs outside its cgroup: no fallback (ADR-0014 §1).
		if s.CgroupDir == nil || !filepath.IsAbs(s.ExecHelper) || !filepath.IsAbs(s.Args[0]) {
			return nil, ErrNoCgroupFD
		}
		cmd := newCmd(s, true)
		if err := cmd.Start(); err != nil {
			if cgroupFDUnsupported(err) {
				return nil, fmt.Errorf("%w: %v", ErrNoCgroupFD, err)
			}
			return nil, err
		}
		return &execProc{cmd: cmd, inCgroup: true}, nil
	}
	if s.CgroupDir != nil {
		cmd := newCmd(s, true)
		err := cmd.Start()
		if err == nil {
			return &execProc{cmd: cmd, inCgroup: true}, nil
		}
		if !cgroupFDUnsupported(err) {
			return nil, err
		}
	}
	cmd := newCmd(s, false)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProc{cmd: cmd, killGroup: s.KillGroup}, nil
}

func cgroupFDUnsupported(err error) bool {
	for _, e := range []error{syscall.EINVAL, syscall.ENOSYS, syscall.E2BIG, syscall.EOPNOTSUPP} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
