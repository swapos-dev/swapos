//go:build !unix

package notify

import (
	"os"
	"path/filepath"
)

const (
	noFollow = 0
	nonBlock = 0
)

// lockCursor only makes the directory: there is no job runtime on this platform.
func lockCursor(path string) (unlock func(), ok bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false
	}
	return func() {}, true
}
