//go:build unix

package daemon

import "syscall"

const (
	// noFollow makes open fail with ELOOP when the final path element is a symlink.
	noFollow = syscall.O_NOFOLLOW
	// noBlock makes open of a FIFO return at once instead of waiting for a writer.
	noBlock = syscall.O_NONBLOCK
)
