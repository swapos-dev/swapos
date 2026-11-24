//go:build linux

package api

import (
	"fmt"
	"net"
	"syscall"
)

// peerUID returns the uid of the process on the other end of c (SO_PEERCRED).
func peerUID(c *net.UnixConn) (uint32, error) {
	p, err := peerCred(c)
	return p.UID, err
}

// peerCred returns the uid and pid of the process on the other end of c.
func peerCred(c *net.UnixConn) (Peer, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var cred *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return Peer{}, err
	}
	if serr != nil {
		return Peer{}, serr
	}
	if cred == nil {
		return Peer{}, fmt.Errorf("no credentials")
	}
	return Peer{UID: cred.Uid, PID: cred.Pid, Known: true}, nil
}
