//go:build !linux

package api

import (
	"errors"
	"net"
)

// openPeerPidfd: there are no pidfds off Linux, so no caller is ever identified
// (and without SO_PEERCRED no connection is accepted at all).
func openPeerPidfd(net.Conn, Peer) (PidFD, error) {
	return nil, errors.New("pidfd is not supported on this platform")
}
