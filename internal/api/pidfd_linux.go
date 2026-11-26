//go:build linux

package api

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

// Syscall and socket option numbers. pidfd_open and pidfd_send_signal have the
// same number on every architecture (the generic table, Linux 5.3 / 5.1);
// syscall.SYS_PIDFD_* are not in the frozen syscall package, and the same
// numbers keep golang.org/x/sys/unix out of the module's direct dependencies.
const (
	sysPidfdOpen       = 434
	sysPidfdSendSignal = 424
	soPeerPidfd        = 77 // SO_PEERPIDFD, Linux 6.5
)

type pidfd struct {
	fd    int
	exact bool // from SO_PEERPIDFD, not pidfd_open of a pid
}

func (p pidfd) Close() error { return syscall.Close(p.fd) }

// Exact reports whether the pidfd is the one the kernel pinned at connect().
func (p pidfd) Exact() bool { return p.exact }

// Alive sends signal 0 through the pidfd: ESRCH means the process has terminated.
func (p pidfd) Alive() bool {
	_, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(p.fd), 0, 0, 0, 0, 0)
	return e == 0
}

// openPeerPidfd takes a pidfd for the process that connected to c. SO_PEERPIDFD
// is exact (the kernel pins the process that called connect). Without it
// (before Linux 6.5) it falls back to pidfd_open of the SO_PEERCRED pid. That
// is racy: the connection may wait in the listen backlog, and the peer may
// exit and its pid be reused before this call; the alive check after the
// cgroup read cannot catch that. The result is marked not exact, and the job
// socket then serves such a caller health, audit and reads of its own tree
// only (Caller.Weak).
func openPeerPidfd(c net.Conn, p Peer) (PidFD, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return nil, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return nil, err
	}
	fd, serr := -1, error(nil)
	if err := raw.Control(func(s uintptr) {
		fd, serr = syscall.GetsockoptInt(int(s), syscall.SOL_SOCKET, soPeerPidfd)
	}); err != nil {
		return nil, err
	}
	if serr == nil && fd >= 0 {
		return pidfd{fd: fd, exact: true}, nil
	}
	if !errors.Is(serr, syscall.ENOPROTOOPT) && !errors.Is(serr, syscall.EINVAL) {
		return nil, fmt.Errorf("SO_PEERPIDFD: %w", serr)
	}
	r, _, e := syscall.Syscall(sysPidfdOpen, uintptr(p.PID), 0, 0)
	if e != 0 {
		return nil, fmt.Errorf("pidfd_open(%d): %w", p.PID, e)
	}
	return pidfd{fd: int(r)}, nil
}
