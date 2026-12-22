//go:build unix

package safeopen

import (
	"errors"
	"os"
	"strings"
	"syscall"
)

// readFlags: never block on a FIFO, never follow a symlink in the last element,
// never become the controlling terminal of the daemon.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW | syscall.O_NOCTTY | syscall.O_CLOEXEC

func isRefusal(err error) bool {
	return err != nil && (errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) ||
		strings.Contains(err.Error(), "path escapes from parent"))
}
