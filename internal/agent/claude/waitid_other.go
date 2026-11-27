//go:build !linux

package claude

import "errors"

// waitUnreaped needs Linux; elsewhere the process group is not killed.
func waitUnreaped(int) error { return errors.New("claude: not supported on this system") }
