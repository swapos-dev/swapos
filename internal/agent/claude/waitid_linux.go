//go:build linux

package claude

import (
	"errors"
	"syscall"
	"unsafe"
)

// waitUnreaped blocks until the child pid has exited and leaves it a zombie
// (waitid with WNOWAIT), so the pid stays its own until someone reaps it.
func waitUnreaped(pid int) error {
	const (
		pPID    = 1
		wExited = 0x4
		wNoWait = 0x01000000
	)
	var info [128]byte // siginfo_t
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info)), wExited|wNoWait, 0, 0)
		switch {
		case errno == 0:
			return nil
		case !errors.Is(errno, syscall.EINTR):
			return errno
		}
	}
}
