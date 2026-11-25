//go:build !unix

package claude

import "os"

// openFlags: this platform has no O_NONBLOCK/O_NOFOLLOW; openUntrusted adds an
// Lstat check before opening (best effort).
const openFlags = os.O_RDONLY

const dirFlags = os.O_RDONLY
