// Package emit is the hook-side sender of audit records: daemon first, a local
// fallback file when the daemon cannot be reached. Auditing never changes the
// policy decision and never blocks the hook beyond a short timeout.
package emit

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/ctxguard"
)

// Timeout bounds the POST to the daemon (the whole hook has a 5 s budget).
const Timeout = 750 * time.Millisecond

// stderr receives the one line printed when even the fallback file fails.
var stderr io.Writer = os.Stderr

// Emit reports rec to the daemon at $SWAPOS_SOCKET. On any failure (no socket
// variable, refused, timeout, non-2xx) it appends rec to
// <state dir>/audit/policy-fallback.jsonl. It returns nothing: the caller must
// not act on an audit failure.
func Emit(ctx context.Context, rec audit.Record) {
	if rec.Time.IsZero() {
		rec.Time = time.Now()
	}
	rec.Time = rec.Time.UTC()
	rec.Clamp()
	if sock := os.Getenv("SWAPOS_SOCKET"); sock != "" {
		if send(ctx, sock, rec) == nil {
			return
		}
	}
	if err := fallback(rec); err != nil {
		fmt.Fprintf(stderr, "swapos audit: record lost: %v\n", err)
	}
}

func send(ctx context.Context, sock string, rec audit.Record) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	c := api.NewClient(sock)
	defer c.Close()
	return c.Audit(ctx, rec)
}

func fallback(rec audit.Record) error {
	dir, err := ctxguard.StateDir()
	if err != nil {
		return err
	}
	w, err := audit.NewWriter(filepath.Join(dir, "audit", audit.FallbackFile))
	if err != nil {
		return err
	}
	defer w.Close()
	return w.Write(rec)
}
