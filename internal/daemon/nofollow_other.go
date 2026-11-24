//go:build !unix

package daemon

// Unavailable here; the Lstat and fd regular-file checks still apply.
const (
	noFollow = 0
	noBlock  = 0
)
