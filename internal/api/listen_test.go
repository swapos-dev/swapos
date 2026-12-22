package api

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// shortDir returns a temp dir with a short path: unix socket paths are limited
// to ~104 bytes and t.TempDir() can be long.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "swapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestAllowed(t *testing.T) {
	cases := []struct {
		uid, self uint32
		want      bool
	}{
		{1000, 1000, true},
		{0, 1000, true}, // root may always connect
		{0, 0, true},    // root daemon, root client
		{1001, 1000, false},
		{65534, 0, false}, // root daemon: nobody is refused
	}
	for _, c := range cases {
		if got := allowed(c.uid, c.self); got != c.want {
			t.Errorf("allowed(%d, %d) = %v, want %v", c.uid, c.self, got, c.want)
		}
	}
}

func TestListenCreatesDirAndMode(t *testing.T) {
	sock := filepath.Join(shortDir(t), "sub", "d.sock")
	old := syscall.Umask(0o000) // hostile umask must not widen the socket
	defer syscall.Umask(old)
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	fi, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	di, _ := os.Stat(filepath.Dir(sock))
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v", di.Mode().Perm())
	}
}

func TestListenRemovesStaleSocket(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	// Make a stale socket: listen, then leave the file behind.
	raw, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	raw.(*net.UnixListener).SetUnlinkOnClose(false)
	raw.Close()
	if fi, err := os.Lstat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("setup: stale socket missing: %v", err)
	}
	l, err := Listen(sock)
	if err != nil {
		t.Fatalf("stale socket must be replaced: %v", err)
	}
	l.Close()
}

func TestListenRefusesLiveSocket(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if _, err := Listen(sock); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second Listen err = %v", err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatal("live socket must not be removed")
	}
}

func TestListenNeverRemovesOtherFiles(t *testing.T) {
	dir := shortDir(t)
	reg := filepath.Join(dir, "file")
	if err := os.WriteFile(reg, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(reg); err == nil {
		t.Fatal("regular file at the path must be an error")
	}
	if b, err := os.ReadFile(reg); err != nil || string(b) != "precious" {
		t.Fatalf("regular file was touched: %q %v", b, err)
	}
	// A symlink (even to a socket) is not a socket either.
	target := filepath.Join(dir, "t.sock")
	l, err := Listen(target)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(link); err == nil {
		t.Fatal("symlink at the path must be an error")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatal("symlink was removed")
	}
	// A directory too.
	if _, err := Listen(dir); err == nil {
		t.Fatal("directory at the path must be an error")
	}
	if _, err := Listen(""); err == nil {
		t.Fatal("empty path must be an error")
	}
}

func TestPeerCheckAcceptsOwnUID(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			c.Close()
		}
		got <- err
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("own-uid connection was not accepted")
	}
}

func TestPeerListenerRejectsOtherUIDs(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: every peer is allowed by the root rule (see TestAllowed)")
	}
	sock := filepath.Join(shortDir(t), "d.sock")
	raw, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var logbuf syncBuf
	// Pretend the daemon runs as a uid that is neither ours nor root: our own
	// connection then looks foreign and must be refused.
	pl := &peerListener{Listener: raw, self: uint32(os.Getuid()) + 12345, logger: log.New(&logbuf, "", 0), allow: allowed}
	defer pl.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := pl.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The rejected connection is closed by the server: a read sees EOF.
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the server to close the connection")
	}
	select {
	case <-accepted:
		t.Fatal("foreign uid was accepted")
	default:
	}
	// The log line is written by the accept goroutine; wait for it briefly.
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logbuf.String(), "rejected connection from uid") {
		if time.Now().After(deadline) {
			t.Fatalf("rejection not logged: %q", logbuf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// syncBuf is a bytes.Buffer safe for one writer goroutine and a reading test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestServeShutsDownOnCancel(t *testing.T) {
	sock := filepath.Join(shortDir(t), "d.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l, NewHandler(newFake(), nil, "v")) }()
	cl := NewClient(sock)
	defer cl.Close()
	if _, err := cl.Health(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if _, err := os.Lstat(sock); err == nil {
		t.Error("socket file should be gone after shutdown")
	}
}

func TestDefaultSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	p := DefaultSocket()
	if os.Getuid() == 0 {
		if p != "/run/swapos/swaposd.sock" {
			t.Fatalf("root default = %s", p)
		}
		return
	}
	if p != "/run/user/4242/swapos/swaposd.sock" {
		t.Fatalf("default = %s", p)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("HOME", "/home/x")
	if p := DefaultSocket(); p != "/home/x/.local/state/swapos/swaposd.sock" {
		t.Fatalf("fallback = %s", p)
	}
}

func TestListenRefusesUnsafeDir(t *testing.T) {
	base := shortDir(t)
	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(open, "d.sock")); err == nil {
		t.Fatal("listened in a world-writable dir")
	}
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(link, "d.sock")); err == nil {
		t.Fatal("listened through a symlinked dir")
	}
}

// TestListenDoesNotTouchProcessUmask: ListenWith used to set a process-wide
// umask around net.Listen, so a directory created concurrently lost mode bits.
func TestListenDoesNotTouchProcessUmask(t *testing.T) {
	base := shortDir(t)
	work := filepath.Join(base, "w")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	stop := make(chan struct{})
	bad := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			d := filepath.Join(work, fmt.Sprintf("d%d", i))
			if err := os.Mkdir(d, 0o700); err != nil {
				continue
			}
			if fi, err := os.Stat(d); err == nil && fi.Mode().Perm() != 0o700 {
				select {
				case bad <- fmt.Sprintf("%s has mode %o, want 700", d, fi.Mode().Perm()):
				default:
				}
				return
			}
			os.Remove(d)
		}
	}()
	for i := 0; i < 400; i++ {
		for _, mode := range []os.FileMode{0o660, 0o600} {
			l, err := ListenWith(filepath.Join(base, "s", "x.sock"), ListenOptions{SocketMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			l.Close()
		}
		select {
		case m := <-bad:
			close(stop)
			wg.Wait()
			t.Fatal(m)
		default:
		}
	}
	close(stop)
	wg.Wait()
	select {
	case m := <-bad:
		t.Fatal(m)
	default:
	}
}

func noPrivDirs(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".sock-") {
			t.Errorf("leftover private dir %s", e.Name())
		}
	}
}

func TestListenCloseRemovesFinalPath(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := ListenWith(sock, ListenOptions{SocketMode: 0o660})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(sock)
	if err != nil || fi.Mode().Perm() != 0o660 || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket = %v %v", fi, err)
	}
	noPrivDirs(t, dir)
	l.Close()
	if _, err := os.Lstat(sock); err == nil {
		t.Fatal("Close must remove the socket path")
	}
	noPrivDirs(t, dir)
}

func TestListenCloseKeepsReplacedPath(t *testing.T) {
	dir := shortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if b, err := os.ReadFile(sock); err != nil || string(b) != "other" {
		t.Fatalf("replacement file was removed or changed: %q %v", b, err)
	}
}

func TestListenErrorLeavesNoPrivateDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can chown to any group")
	}
	dir := shortDir(t)
	sock := filepath.Join(dir, "d.sock")
	// A group the daemon is not in makes Lchown fail for a non-root user.
	gid := uint32(os.Getgid()) + 4242
	if _, err := ListenWith(sock, ListenOptions{SocketMode: 0o660, DirGID: &gid}); err == nil {
		t.Fatal("expected a chgrp error")
	}
	if _, err := os.Lstat(sock); err == nil {
		t.Fatal("final path must stay untouched on error")
	}
	noPrivDirs(t, dir)
}

func TestIDRejectsDotNames(t *testing.T) {
	for _, id := range []string{".", "..", ".hidden", "-x"} {
		if idRe.MatchString(id) {
			t.Errorf("id %q accepted", id)
		}
	}
	for _, id := range []string{"a", "job-1", "x.y_z"} {
		if !idRe.MatchString(id) {
			t.Errorf("id %q rejected", id)
		}
	}
}

func TestListenSweepsALeftoverPrivateDir(t *testing.T) {
	dir := shortDir(t)
	left := filepath.Join(dir, privPrefix+"123")
	if err := os.MkdirAll(filepath.Join(left, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, privPrefix+"link")
	if err := os.Symlink(t.TempDir(), other); err != nil {
		t.Fatal(err)
	}
	l, err := ListenWith(filepath.Join(dir, "s.sock"), ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := os.Lstat(left); !os.IsNotExist(err) {
		t.Fatalf("leftover private dir still there: %v", err)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Fatalf("a link with the prefix must be left alone: %v", err)
	}
	if !IsPrivateSocketDir(filepath.Base(left)) || IsPrivateSocketDir("s.sock") {
		t.Fatal("IsPrivateSocketDir")
	}
}
