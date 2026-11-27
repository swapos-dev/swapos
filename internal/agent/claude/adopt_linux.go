//go:build linux

package claude

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// Syscall numbers are the same on every Linux architecture since 5.3.
const (
	sysPidfdOpen       = 434
	sysPidfdSendSignal = 424
)

// PidfdAttacher is the default Attacher: it holds a pidfd (Linux 5.3+), so a signal
// can never reach a process that took over the pid number later.
type PidfdAttacher struct{}

// Attach implements Attacher.
func (PidfdAttacher) Attach(pid int) (AttachedProc, error) {
	fd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if errno != 0 {
		return nil, fmt.Errorf("claude: pidfd_open %d: %w", pid, errno)
	}
	return &pidfdProc{pid: pid, fd: int(fd)}, nil
}

type pidfdProc struct {
	pid  int
	fd   int
	once sync.Once
}

func (p *pidfdProc) PID() int       { return p.pid }
func (p *pidfdProc) InCgroup() bool { return true } // adopted by cgroup membership

// Signal sends s through the pidfd.
func (p *pidfdProc) Signal(s os.Signal) error {
	sig, ok := s.(syscall.Signal)
	if !ok {
		return fmt.Errorf("claude: unsupported signal %v", s)
	}
	_, _, errno := syscall.Syscall6(sysPidfdSendSignal, uintptr(p.fd), uintptr(sig), uintptr(unsafe.Pointer(nil)), 0, 0, 0)
	switch errno {
	case 0:
		return nil
	case syscall.ESRCH:
		return os.ErrProcessDone
	}
	return errno
}

// poll reports whether the process has exited; timeoutMs < 0 blocks.
func (p *pidfdProc) poll(timeoutMs int) (bool, error) {
	ep, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return false, err
	}
	defer syscall.Close(ep)
	ev := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(p.fd)}
	if err := syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, p.fd, &ev); err != nil {
		return false, err
	}
	var out [1]syscall.EpollEvent
	for {
		n, err := syscall.EpollWait(ep, out[:], timeoutMs)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return n > 0, err
	}
}

// Exited reports whether the process has terminated (a zombie counts).
func (p *pidfdProc) Exited() bool {
	done, err := p.poll(0)
	return err != nil || done
}

// Wait blocks until the process exits. The process is not our child, so its exit
// status is not available: the result is ErrExitUnknown.
func (p *pidfdProc) Wait() error {
	defer p.Close()
	if _, err := p.poll(-1); err != nil {
		return err
	}
	return ErrExitUnknown
}

// Close releases the pidfd.
func (p *pidfdProc) Close() error {
	p.once.Do(func() { _ = syscall.Close(p.fd) })
	return nil
}
