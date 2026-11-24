//go:build unix

package audit

import "syscall"

// noFollow makes open fail with ELOOP when the final path element is a symlink.
const noFollow = syscall.O_NOFOLLOW
