package api

import (
	"log"
	"net"
	"os"
)

// allowed is the peer rule: the daemon's own uid, or root.
func allowed(uid, selfUID uint32) bool { return uid == selfUID || uid == 0 }

// PeerChecked wraps l so that Accept only returns connections whose peer
// credentials (SO_PEERCRED) pass allowed. Other connections are closed and
// logged once. Connections that are not unix sockets, or whose credentials
// cannot be read (including every connection on platforms without SO_PEERCRED),
// are rejected.
func PeerChecked(l net.Listener, logger *log.Logger) net.Listener {
	return &peerListener{Listener: l, self: uint32(os.Getuid()), logger: logger}
}

type peerListener struct {
	net.Listener
	self   uint32
	logger *log.Logger
}

func (p *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := p.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uc, ok := c.(*net.UnixConn)
		if !ok {
			c.Close()
			p.logf("api: rejected a connection that is not a unix socket")
			continue
		}
		uid, err := peerUID(uc)
		if err != nil {
			uc.Close()
			p.logf("api: rejected connection: cannot read peer credentials: %v", err)
			continue
		}
		if !allowed(uid, p.self) {
			uc.Close()
			p.logf("api: rejected connection from uid %d", uid)
			continue
		}
		return uc, nil
	}
}

func (p *peerListener) logf(format string, a ...any) {
	if p.logger != nil {
		p.logger.Printf(format, a...)
	}
}
