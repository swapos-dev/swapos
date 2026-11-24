//go:build !unix

package pool

import "io/fs"

// Unavailable here; the Lstat and fd regular-file checks still apply.
const (
	noFollow = 0
	noBlock  = 0
)

func ownedByEuid(fs.FileInfo) bool { return true }
