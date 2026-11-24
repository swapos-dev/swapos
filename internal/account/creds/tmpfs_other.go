//go:build !linux

package creds

import "errors"

// onTmpfs is only implemented on Linux.
func onTmpfs(string) (bool, error) {
	return false, errors.ErrUnsupported
}
