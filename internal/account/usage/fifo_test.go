//go:build unix

package usage

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A job can plant a FIFO as .credentials.json; opening it blocks until a
// writer shows up. TokenFromConfigDir must refuse it without blocking.
func TestTokenFromConfigDirFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, ".credentials.json"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	type res struct {
		tok string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		tok, err := TokenFromConfigDir(dir)
		ch <- res{tok, err}
	}()
	select {
	case r := <-ch:
		if !errors.Is(r.err, ErrBadCredentials) || r.tok != "" {
			t.Fatalf("fifo: %q %v", r.tok, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TokenFromConfigDir blocked on a FIFO")
	}
}
