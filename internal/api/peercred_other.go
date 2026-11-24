//go:build !linux

package api

import (
	"errors"
	"net"
)

// peerUID is a stub: without SO_PEERCRED every connection is rejected.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("peer credentials are not supported on this platform")
}
