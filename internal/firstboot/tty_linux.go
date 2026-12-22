package firstboot

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// echoOffFunc switches terminal echo off for a secret. tty is false only when
// the input is known not to be a terminal: the caller then just reads the line.
// An error means "do not read the secret". restore must be called once the line
// is read.
type echoOffFunc func() (restore func(), tty bool, err error)

// termOps is the terminal of the input. Tests replace it.
type termOps struct {
	get func() (*unix.Termios, error)
	// quiet applies the settings with echo off and discards typeahead.
	quiet func(*unix.Termios) error
	// put applies the saved settings again.
	put func(*unix.Termios) error
}

// ttySignals are the signals that end the wizard while echo is off. Each one
// restores the terminal first.
var ttySignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTSTP}

// sigHooks are replaceable in tests.
type sigHooks struct {
	notify func(c chan<- os.Signal, sig ...os.Signal)
	stop   func(c chan<- os.Signal)
	exit   func(code int)
}

var realSigHooks = sigHooks{signal.Notify, signal.Stop, os.Exit}

// echoOffFor returns the echo switch of a wizard that reads from r. It is nil
// when r is not a file (nothing to switch).
func echoOffFor(r io.Reader) echoOffFunc {
	f, ok := r.(*os.File)
	if !ok {
		return nil
	}
	fd := int(f.Fd())
	return newEchoOff(termOps{
		get:   func() (*unix.Termios, error) { return unix.IoctlGetTermios(fd, unix.TCGETS) },
		quiet: func(t *unix.Termios) error { return unix.IoctlSetTermios(fd, unix.TCSETSF, t) },
		put:   func(t *unix.Termios) error { return unix.IoctlSetTermios(fd, unix.TCSETS, t) },
	}, realSigHooks)
}

func newEchoOff(ops termOps, h sigHooks) echoOffFunc {
	return func() (func(), bool, error) {
		old, err := ops.get()
		if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) {
			return func() {}, false, nil // not a terminal
		}
		if err != nil {
			return nil, true, err // unknown: never read a secret with echo on
		}
		// Listen before echo goes off, so that no signal can arrive in between
		// and leave the console silent.
		sig := make(chan os.Signal, 1)
		done := make(chan struct{})
		h.notify(sig, ttySignals...)
		saved := *old
		quiet := *old
		quiet.Lflag &^= unix.ECHO
		if err := ops.quiet(&quiet); err != nil {
			h.stop(sig)
			// The settings may have been applied in part.
			_ = ops.put(&saved)
			return nil, true, err
		}
		go func() {
			select {
			case s := <-sig:
				_ = ops.put(&saved)
				code := 130
				if n, ok := s.(syscall.Signal); ok {
					code = 128 + int(n)
				}
				h.exit(code)
			case <-done:
			}
		}()
		return func() {
			h.stop(sig)
			close(done)
			_ = ops.put(&saved)
		}, true, nil
	}
}
