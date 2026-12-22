package firstboot

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// echoOffFunc switches terminal echo off for a secret. tty is false when the
// input is not a terminal: the caller then just reads the line. restore must be
// called once the line is read.
type echoOffFunc func() (restore func(), tty bool, err error)

// echoOffFor returns the echo switch of a wizard that reads from r. It is nil
// when r is not a file (nothing to switch).
func echoOffFor(r io.Reader) echoOffFunc {
	f, ok := r.(*os.File)
	if !ok {
		return nil
	}
	fd := int(f.Fd())
	return func() (func(), bool, error) {
		old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
		if err != nil {
			return func() {}, false, nil // not a terminal
		}
		quiet := *old
		quiet.Lflag &^= unix.ECHO
		if err := unix.IoctlSetTermios(fd, unix.TCSETS, &quiet); err != nil {
			return nil, true, err
		}
		put := func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }
		// Ctrl-C must not leave the console silent.
		sig := make(chan os.Signal, 1)
		done := make(chan struct{})
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			select {
			case <-sig:
				put()
				os.Exit(130)
			case <-done:
			}
		}()
		return func() {
			signal.Stop(sig)
			close(done)
			put()
		}, true, nil
	}
}
