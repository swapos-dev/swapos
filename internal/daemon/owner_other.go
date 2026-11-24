//go:build !unix

package daemon

import "errors"

func checkRootOwned(string, uint32) error {
	return errors.New("managed settings are only supported on unix systems")
}
