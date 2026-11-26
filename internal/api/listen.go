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
	"sync"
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

// umaskMu serializes the temporary umask change in Listen (umask is per process).
var umaskMu sync.Mutex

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

	umaskMu.Lock()
	old := syscall.Umask(int(0o777 &^ mode)) // the socket is created with its final mode from the start
	l, err := net.Listen("unix", path)
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("api: listen %s: %w", path, err)
	}
	groupMode := opt.DirGID != nil && mode&0o070 != 0
	if groupMode {
		// path lies in a directory only the daemon can write to.
		if err := os.Lchown(path, -1, int(*opt.DirGID)); err != nil {
			l.Close()
			return nil, fmt.Errorf("api: chgrp socket: %w", err)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		l.Close()
		return nil, fmt.Errorf("api: chmod socket: %w", err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&fs.ModeSocket == 0 || fi.Mode().Perm() != mode {
		l.Close()
		return nil, fmt.Errorf("api: socket %s is not a %04o socket after creation", path, mode)
	}
	if groupMode {
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Gid != *opt.DirGID {
			l.Close()
			return nil, fmt.Errorf("api: socket %s does not have group %d after creation", path, *opt.DirGID)
		}
	}
	allow := opt.Allow
	if allow == nil {
		allow = allowed
	}
	return PeerCheckedFunc(l, log.Default(), allow), nil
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
