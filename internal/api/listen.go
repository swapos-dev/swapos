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
func Listen(path string) (net.Listener, error) {
	if path == "" {
		return nil, errors.New("api: empty socket path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("api: create socket dir: %w", err)
	}
	if err := checkDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := removeStale(path); err != nil {
		return nil, err
	}

	umaskMu.Lock()
	old := syscall.Umask(0o177) // the socket is created 0600 from the start
	l, err := net.Listen("unix", path)
	syscall.Umask(old)
	umaskMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("api: listen %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, fmt.Errorf("api: chmod socket: %w", err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&fs.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		l.Close()
		return nil, fmt.Errorf("api: socket %s is not a 0600 socket after creation", path)
	}
	return PeerChecked(l, log.Default()), nil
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
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ConnContext: withPeer}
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
