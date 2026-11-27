//go:build !linux

package claude

import "errors"

// PidfdAttacher needs Linux pidfds; elsewhere Adopt finds nothing to adopt.
type PidfdAttacher struct{}

// Attach implements Attacher.
func (PidfdAttacher) Attach(int) (AttachedProc, error) {
	return nil, errors.New("claude: adopting a process needs Linux pidfd")
}
