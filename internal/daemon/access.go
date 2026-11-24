package daemon

import "syscall"

// writable reports whether the current process may write to path.
func writable(path string) bool { return syscall.Access(path, 0x2) == nil } // W_OK
