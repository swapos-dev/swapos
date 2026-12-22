package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DefaultSocket is where the daemon listens and the CLI connects when nothing
// else is configured: /run/swapos/swaposd.sock for root, otherwise
// $XDG_RUNTIME_DIR/swapos/swaposd.sock, falling back to
// ~/.local/state/swapos/swaposd.sock.
func DefaultSocket() string {
	if os.Getuid() == 0 {
		return "/run/swapos/swaposd.sock"
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "swapos", "swaposd.sock")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "swapos", "swaposd.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("swapos-%d", os.Getuid()), "swaposd.sock")
}

// Listen creates the unix socket at path with mode 0600 and returns a listener
// that only accepts peers running as the daemon's own uid or root (SO_PEERCRED).
//
// The parent directory is created with 0700 if missing. A leftover socket from
// a crashed daemon is removed, but only if it is a socket and nothing answers on
// it; any other file at path is never touched.
func Listen(path string) (net.Listener, error) { return ListenWith(path, ListenOptions{}) }

// ListenOptions changes what Listen fixes: the zero value is Listen.
type ListenOptions struct {
	// SocketMode is the mode of the socket (default 0600). With a group mode such
	// as 0660 the socket's group is DirGID, when that is set.
	SocketMode os.FileMode
	// DirMode, when non-zero, is the mode the socket directory is set to. The
	// directory must be owned by the daemon's uid and not a symlink (it is
	// changed through an open handle, never by path); a mode that grants write
	// to group or others is refused. DirGID, when set, is its group.
	DirMode os.FileMode
	DirGID  *uint32
	// ParentMode, when non-zero, is set on the directory above the socket
	// directory (the job socket needs /run/swapos to be 0711).
	ParentMode os.FileMode
	// Allow is the peer rule; nil means "the daemon's own uid or root".
	Allow func(uid, self uint32) bool
}

// ListenWith is Listen with options (see ListenOptions).
func ListenWith(path string, opt ListenOptions) (net.Listener, error) {
	if path == "" {
		return nil, errors.New("api: empty socket path")
	}
	mode := opt.SocketMode
	if mode == 0 {
		mode = 0o600
	}
	if mode&^0o770 != 0 || mode&0o600 != 0o600 {
		return nil, fmt.Errorf("api: socket mode %o is not allowed (owner rw, optional group, nothing for others)", mode)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("api: create socket dir: %w", err)
	}
	if opt.ParentMode != 0 {
		if err := fixDir(filepath.Dir(dir), opt.ParentMode, nil); err != nil {
			return nil, err
		}
	}
	if opt.DirMode != 0 {
		if opt.DirMode&0o022 != 0 {
			return nil, fmt.Errorf("api: socket dir mode %o grants write to group or others", opt.DirMode)
		}
		if err := fixDir(dir, opt.DirMode, opt.DirGID); err != nil {
			return nil, err
		}
	}
	if err := checkDir(dir); err != nil {
		return nil, err
	}
	if opt.DirMode != 0 {
		if err := checkDirMode(dir, opt.DirMode, opt.DirGID); err != nil {
			return nil, err
		}
	}
	if err := removeStale(path); err != nil {
		return nil, err
	}

	l, err := listenPrivate(path, dir, mode, opt)
	if err != nil {
		return nil, err
	}
	allow := opt.Allow
	if allow == nil {
		allow = allowed
	}
	return PeerCheckedFunc(l, log.Default(), allow), nil
}

// listenPrivate binds the socket inside a private 0700 directory next to path,
// fixes its mode and group there, then links it onto path. No process-wide
// state (umask) is touched: nobody else can reach the socket until it is final.
func listenPrivate(path, dir string, mode os.FileMode, opt ListenOptions) (net.Listener, error) {
	sweepPrivate(dir)
	priv, err := os.MkdirTemp(dir, privPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("api: create private socket dir: %w", err)
	}
	defer os.RemoveAll(priv) // after a successful rename it is empty
	if err := os.Chmod(priv, 0o700); err != nil {
		return nil, fmt.Errorf("api: chmod private socket dir: %w", err)
	}
	tmp := filepath.Join(priv, "s")
	nl, err := net.Listen("unix", tmp)
	if err != nil {
		return nil, fmt.Errorf("api: listen %s (bound first at %s): %w", path, tmp, err)
	}
	ul := nl.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	fail := func(format string, args ...any) (net.Listener, error) {
		ul.Close()
		return nil, fmt.Errorf(format, args...)
	}
	groupMode := opt.DirGID != nil && mode&0o070 != 0
	if groupMode {
		if err := os.Lchown(tmp, -1, int(*opt.DirGID)); err != nil {
			return fail("api: chgrp socket: %w", err)
		}
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return fail("api: chmod socket: %w", err)
	}
	check := func(p string) (os.FileInfo, error) {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&fs.ModeSocket == 0 || fi.Mode().Perm() != mode {
			return nil, fmt.Errorf("api: socket %s is not a %04o socket after creation", path, mode)
		}
		if groupMode {
			if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Gid != *opt.DirGID {
				return nil, fmt.Errorf("api: socket %s does not have group %d after creation", path, *opt.DirGID)
			}
		}
		return fi, nil
	}
	pfi, err := check(tmp)
	if err != nil {
		return fail("%w", err)
	}
	// A hard link, unlike a rename, fails when the path exists, so a second
	// daemon that started at the same moment cannot take over the path.
	if err := os.Link(tmp, path); err != nil {
		return fail("api: install socket %s: %w", path, err)
	}
	fi, err := check(path)
	if err == nil && !os.SameFile(pfi, fi) {
		err = fmt.Errorf("api: socket %s is not the one just created", path)
	}
	if err != nil {
		// Remove the path only if it is still our socket.
		if cur, e := os.Lstat(path); e == nil && os.SameFile(pfi, cur) {
			os.Remove(path)
		}
		return fail("%w", err)
	}
	return &pathListener{UnixListener: ul, path: path, fi: fi}, nil
}

// pathListener removes the final socket path on Close, like a plain unix
// listener would, but only while the path is still the socket it created.
type pathListener struct {
	*net.UnixListener
	path string
	fi   os.FileInfo
}

// Addr reports the final path, not the private one the socket was bound at.
func (l *pathListener) Addr() net.Addr { return &net.UnixAddr{Name: l.path, Net: "unix"} }

func (l *pathListener) Close() error {
	err := l.UnixListener.Close()
	if cur, e := os.Lstat(l.path); e == nil && os.SameFile(l.fi, cur) {
		os.Remove(l.path)
	}
	return err
}

// fixDir sets the mode (and group) of a directory the daemon owns, through an
// open handle: a symlink is refused and nothing is changed by path.
func fixDir(dir string, mode os.FileMode, gid *uint32) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("api: socket dir %s: %w", dir, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("api: socket dir %s: %w", dir, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("api: socket dir %s is not owned by the daemon's uid %d", dir, os.Getuid())
	}
	if fi.Mode().Perm() != mode {
		if err := f.Chmod(mode); err != nil {
			return fmt.Errorf("api: chmod %s: %w", dir, err)
		}
	}
	if gid != nil && st.Gid != *gid {
		if err := f.Chown(-1, int(*gid)); err != nil {
			return fmt.Errorf("api: chgrp %s: %w", dir, err)
		}
	}
	return nil
}

// checkDirMode verifies what fixDir set: the exact mode and, when given, group.
func checkDirMode(dir string, mode os.FileMode, gid *uint32) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("api: socket dir: %w", err)
	}
	if fi.Mode().Perm() != mode {
		return fmt.Errorf("api: socket dir %s has mode %o, want %o", dir, fi.Mode().Perm(), mode)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); gid != nil && (!ok || st.Gid != *gid) {
		return fmt.Errorf("api: socket dir %s has the wrong group (want %d)", dir, *gid)
	}
	return nil
}

// checkDir refuses a socket directory that another user could use to swap or
// plant the socket: it must be a real directory (not a symlink), owned by the
// daemon's uid, and not writable by group or others.
func checkDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("api: socket dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("api: socket dir %s is not a directory (symlinks are refused)", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("api: socket dir %s is writable by group or others (mode %o)", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("api: socket dir %s is owned by uid %d, not %d", dir, st.Uid, os.Getuid())
	}
	return nil
}

func removeStale(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("api: stat %s: %w", path, err)
	}
	if fi.Mode()&fs.ModeSocket == 0 {
		return fmt.Errorf("api: %s exists and is not a socket; refusing to remove it", path)
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		c.Close()
		return fmt.Errorf("api: %s is in use by another process", path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("api: cannot tell whether socket %s is stale: %w", path, err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("api: remove stale socket: %w", err)
	}
	return nil
}

// Serve serves h on l until ctx is cancelled, then shuts down gracefully. It
// returns nil after a clean shutdown.
func Serve(ctx context.Context, l net.Listener, h http.Handler) error {
	return ServeWith(ctx, l, h, withPeer)
}

// JobServer is the ServeWith option for the job socket, which every job can
// reach: idle and read timeouts so that a stalled peer does not keep a
// connection, a write timeout, and a small header limit (ADR-0014 §6). No route
// streams, so one write timeout fits all.
func JobServer(srv *http.Server) {
	srv.IdleTimeout = 30 * time.Second
	srv.ReadTimeout = 30 * time.Second
	srv.WriteTimeout = 60 * time.Second
	srv.MaxHeaderBytes = 16 << 10
}

// ServeWith is Serve with the per-connection context function (http.Server's
// ConnContext). The job socket uses it to resolve the caller's job once, when the
// connection is accepted (Identifier.ConnContext).
func ServeWith(ctx context.Context, l net.Listener, h http.Handler, connContext func(context.Context, net.Conn) context.Context, opts ...func(*http.Server)) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ConnContext: connContext}
	for _, o := range opts {
		o(srv)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			srv.Close()
		}
	}()
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		<-done
		return nil
	}
	// Serve failed on its own: make sure the goroutine ends too.
	srv.Close()
	return err
}

// privPrefix names the private directories listenPrivate binds sockets in.
const privPrefix = ".sock-"

// sweepPrivate removes private socket directories left by a daemon that was
// killed while it created a socket. dir is writable by the daemon only (checked
// before), so only this uid can have made them; links and other owners are left
// alone.
func sweepPrivate(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), privPrefix) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Geteuid()) {
			continue
		}
		os.RemoveAll(p)
	}
}

// IsPrivateSocketDir reports whether name is a private directory ListenWith
// uses while it creates a socket.
func IsPrivateSocketDir(name string) bool { return strings.HasPrefix(name, privPrefix) }
