//go:build unix

package pool

import (
	"io/fs"
	"os"
	"syscall"
)

const (
	// noFollow makes open fail with ELOOP when the final path element is a symlink.
	noFollow = syscall.O_NOFOLLOW
	// noBlock makes open of a FIFO return at once instead of waiting for a writer.
	noBlock = syscall.O_NONBLOCK
)

// ownedByEuid reports whether the file belongs to this process's effective user.
func ownedByEuid(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return !ok || int(st.Uid) == os.Geteuid()
}
