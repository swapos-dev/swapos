//go:build !unix

package policy

import "errors"

// Job mode needs file ownership checks that this platform lacks: fail safe.
func checkTrustedDir(dir string) error {
	return errors.New("policy: job mode is not supported on this platform")
}

func markerState(path string, uid int) (listed, trusted bool) { return false, false }

func registeredJobHome() (string, bool) { return "", false }

func checkTrustedFile(path string) error {
	return errors.New("policy: job mode is not supported on this platform")
}
