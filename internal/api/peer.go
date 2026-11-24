package api

import (
	"context"
	"log"
	"net"
	"os"
)

// Peer is who is on the other end of a connection, from SO_PEERCRED.
type Peer struct {
	UID   uint32
	PID   int32
	Known bool
}

type peerKey struct{}

// PeerFrom returns the peer of the connection a request came in on; Known is
// false when it is not known (a test server, an unsupported platform).
func PeerFrom(ctx context.Context) Peer {
	p, _ := ctx.Value(peerKey{}).(Peer)
	return p
}

// withPeer is http.Server.ConnContext: it stores the connection's peer in the
// context of its requests.
func withPeer(ctx context.Context, c net.Conn) context.Context {
	if uc, ok := c.(*net.UnixConn); ok {
		if p, err := peerCred(uc); err == nil {
			return context.WithValue(ctx, peerKey{}, p)
		}
	}
	return ctx
}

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
