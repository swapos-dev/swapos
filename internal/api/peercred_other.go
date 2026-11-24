//go:build !linux

package api

import (
	"errors"
	"net"
)

var errNoPeerCred = errors.New("peer credentials are not supported on this platform")

// peerUID is a stub: without SO_PEERCRED every connection is rejected.
func peerUID(*net.UnixConn) (uint32, error) { return 0, errNoPeerCred }

func peerCred(*net.UnixConn) (Peer, error) { return Peer{}, errNoPeerCred }
