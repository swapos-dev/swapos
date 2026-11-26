package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
)

// Who calls on the job socket (ADR-0014 §6). The identity comes from the peer's
// cgroup, resolved once when the connection is accepted. The caller never sends
// its job id.

// PidFD is a handle on the peer process, taken at accept.
type PidFD interface {
	// Alive reports whether the process has not terminated yet.
	Alive() bool
	Close() error
}

// Identifier maps a connection's peer to the job whose cgroup it is in.
type Identifier struct {
	// CgroupRoot is the job cgroup root as /proc/<pid>/cgroup shows it, i.e.
	// relative to the cgroup namespace root, e.g. "/swapos". A job's cgroup is
	// exactly CgroupRoot + "/" + <job id>.
	CgroupRoot string
	// Log gets one debug line for every connection that could not be identified.
	Log *slog.Logger

	// Open takes the pidfd of the peer; nil means the real one (SO_PEERPIDFD, else
	// pidfd_open of the SO_PEERCRED pid). ReadCgroup returns the content of
	// /proc/<pid>/cgroup; nil means the real file. Both are replaced in tests.
	Open       func(c net.Conn, p Peer) (PidFD, error)
	ReadCgroup func(pid int32) ([]byte, error)
}

// Resolve returns the job the peer runs in, or "" (no job, peer gone, anything
// unclear). Order matters: pidfd first, then the cgroup file, then a liveness
// check on the pidfd, so that a pid that was reused in between is never trusted.
func (i *Identifier) Resolve(c net.Conn, p Peer) string { return i.ResolveCaller(c, p).Job }

// ResolveCaller is Resolve with the exactness of the identification: Weak is
// set when the pidfd came from pidfd_open of the SO_PEERCRED pid (Linux before
// 6.5) instead of SO_PEERPIDFD.
func (i *Identifier) ResolveCaller(c net.Conn, p Peer) Caller {
	id, weak, why := i.resolve(c, p)
	if id == "" && i.Log != nil {
		i.Log.Debug("job socket: caller has no job", "reason", why, "pid", p.PID, "uid", p.UID)
	}
	return Caller{Job: id, Weak: id != "" && weak}
}

// exactPidFD is implemented by a PidFD that says whether it is exact. One that
// does not say (a test fake) counts as exact.
type exactPidFD interface{ Exact() bool }

func (i *Identifier) resolve(c net.Conn, p Peer) (job string, weak bool, why string) {
	if !p.Known || p.PID <= 0 {
		return "", false, "peer unknown"
	}
	open := i.Open
	if open == nil {
		open = openPeerPidfd
	}
	fd, err := open(c, p)
	if err != nil {
		return "", false, fmt.Sprintf("pidfd: %v", err)
	}
	defer fd.Close()
	read := i.ReadCgroup
	if read == nil {
		read = readProcCgroup
	}
	raw, err := read(p.PID)
	if err != nil {
		return "", false, fmt.Sprintf("read cgroup: %v", err)
	}
	id, ok := jobFromCgroup(string(raw), i.CgroupRoot)
	if !ok {
		return "", false, "not in a job cgroup"
	}
	if !fd.Alive() {
		return "", false, "peer is gone"
	}
	e, has := fd.(exactPidFD)
	return id, has && !e.Exact(), ""
}

// ConnContext is http.Server.ConnContext for the job socket: the peer
// credentials (as withPeer) and the caller's job.
func (i *Identifier) ConnContext(ctx context.Context, c net.Conn) context.Context {
	if ic, ok := c.(*identConn); ok { // resolved already, off the accept loop
		return context.WithValue(withPeer(ctx, ic.UnixConn), callerKey{}, ic.caller)
	}
	ctx = withPeer(ctx, c)
	return context.WithValue(ctx, callerKey{}, i.ResolveCaller(c, PeerFrom(ctx)))
}

// Caller is who is on the other end of a job-socket connection.
type Caller struct {
	// Job is the id of the job whose cgroup the peer is in; "" when the peer is
	// in none, is gone, or cannot be identified (it then gets health only).
	Job string
	// Weak: the peer was identified through pidfd_open of its SO_PEERCRED pid
	// (Linux before 6.5), where a reused pid is possible. A weak caller may read
	// its own tree and write audit records; it may not submit or kill.
	Weak bool
}

type callerKey struct{}

// CallerFrom returns the caller of the connection a request came in on.
func CallerFrom(ctx context.Context) Caller {
	c, _ := ctx.Value(callerKey{}).(Caller)
	return c
}

// WithCaller returns ctx carrying c (tests, and servers that identify callers
// another way).
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// jobFromCgroup returns the job id of the `0::` line of a /proc/<pid>/cgroup
// file when its path is exactly root + "/" + id, with a valid id. Other lines
// (cgroup v1 hierarchies) are ignored; a path below the job's cgroup, a longer
// name that merely starts with root + "/" + id, or a deleted cgroup is no match.
func jobFromCgroup(content, root string) (string, bool) {
	root = strings.TrimRight(root, "/")
	var path string
	found := 0
	for _, line := range strings.Split(content, "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			path = rest
			found++
		}
	}
	if found != 1 {
		return "", false
	}
	id, ok := strings.CutPrefix(path, root+"/")
	if !ok || !idRe.MatchString(id) {
		return "", false
	}
	return id, true
}

// maxCgroupFile caps what is read of /proc/<pid>/cgroup.
const maxCgroupFile = 64 << 10

func readProcCgroup(pid int32) ([]byte, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxCgroupFile))
}
