//go:build unix

package claude

import (
	"os"
	"syscall"
)

// openFlags: never block on a FIFO, never follow a symlink at the last element.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW

// dirFlags opens a directory only (a symlink or file is refused).
const dirFlags = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW
