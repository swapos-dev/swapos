package api

import (
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

// Connection limits of the job socket: it is reachable by every job, so a job
// must not be able to use up the daemon's file descriptors (ADR-0014 §6).
const (
	MaxJobConns          = 256 // all callers together
	MaxJobConnsPerCaller = 16  // per job (cgroup); unidentified peers share one slot group
)

// ConnLimits are the caps of NewJobListener; zero means the defaults above.
type ConnLimits struct {
	Global, PerCaller int
}

// identConn is an accepted connection whose caller has been resolved. Closing
// it gives its slots back.
type identConn struct {
	*net.UnixConn
	caller  Caller
	release func()
	once    sync.Once
}

func (c *identConn) Close() error {
	c.once.Do(c.release)
	return c.UnixConn.Close()
}

// NewJobListener wraps l (already peer-checked) for the job socket: it limits
// open connections globally and per caller, and resolves each connection's
// caller in its own goroutine, so that one slow peer cannot hold up accepting
// the others. The connections it returns are read by Identifier.ConnContext.
// A connection over a limit is closed at once.
func NewJobListener(l net.Listener, id *Identifier, lim ConnLimits, log *slog.Logger) net.Listener {
	if lim.Global <= 0 {
		lim.Global = MaxJobConns
	}
	if lim.PerCaller <= 0 {
		lim.PerCaller = MaxJobConnsPerCaller
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	jl := &jobListener{inner: l, id: id, lim: lim, log: log,
		per: map[string]int{}, ready: make(chan net.Conn, 16), done: make(chan struct{})}
	go jl.run()
	return jl
}

type jobListener struct {
	inner net.Listener
	id    *Identifier
	lim   ConnLimits
	log   *slog.Logger

	mu    sync.Mutex
	total int
	per   map[string]int

	ready chan net.Conn
	done  chan struct{}
	once  sync.Once
	err   error
}

func (l *jobListener) stop(err error) {
	l.once.Do(func() {
		l.err = err
		close(l.done)
	})
}

// Backoff after a failed accept, as net/http does: EMFILE, ENFILE and
// ECONNABORTED must not end the server, or a job that uses up the descriptors
// could stop the daemon.
const (
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

func (l *jobListener) run() {
	var delay time.Duration
	for {
		c, err := l.inner.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				l.stop(err)
				return
			}
			if delay == 0 {
				delay = acceptBackoffMin
			} else if delay *= 2; delay > acceptBackoffMax {
				delay = acceptBackoffMax
			}
			l.log.Warn("job socket: accept failed, retrying", "error", err, "in", delay)
			select {
			case <-time.After(delay):
				continue
			case <-l.done:
				return
			}
		}
		delay = 0
		uc, ok := c.(*net.UnixConn)
		if !ok {
			c.Close()
			continue
		}
		l.mu.Lock()
		over := l.total >= l.lim.Global
		if !over {
			l.total++
		}
		l.mu.Unlock()
		if over {
			uc.Close()
			l.log.Warn("job socket: connection refused, too many open", "limit", l.lim.Global)
			continue
		}
		go l.resolve(uc)
	}
}

func (l *jobListener) resolve(uc *net.UnixConn) {
	peer, _ := peerCred(uc)
	caller := l.id.ResolveCaller(uc, peer)
	l.mu.Lock()
	if l.per[caller.Job] >= l.lim.PerCaller {
		l.total--
		l.mu.Unlock()
		uc.Close()
		l.log.Warn("job socket: connection refused, too many open for one caller", "job", caller.Job, "limit", l.lim.PerCaller)
		return
	}
	l.per[caller.Job]++
	l.mu.Unlock()
	ic := &identConn{UnixConn: uc, caller: caller, release: func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total--
		if l.per[caller.Job]--; l.per[caller.Job] <= 0 {
			delete(l.per, caller.Job)
		}
	}}
	select {
	case l.ready <- ic:
	case <-l.done:
		ic.Close()
	}
}

func (l *jobListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.done:
		return nil, l.err
	}
}

func (l *jobListener) Close() error {
	l.stop(net.ErrClosed)
	return l.inner.Close()
}

func (l *jobListener) Addr() net.Addr { return l.inner.Addr() }
