package daemon

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
)

// fallbackImporter imports a finished job's policy-fallback.jsonl into the daemon
// audit log (ADR-0014 §6) just before its state directory is removed. The
// records come from the job, so they are marked unverified by audit.
//
// "Imported" is a marker file in a root-only directory (never in the job's tree),
// created before the import and deleted once the job's directories are gone: a
// removal that fails and is retried, or a daemon restart in between, never imports
// the same file twice.
type fallbackImporter struct {
	stateRoot string // <job_state_dir>
	markers   string // root-only directory of "imported" markers
	sink      func(audit.Record) error
	log       *slog.Logger
	terminal  map[string]bool // ids seen finished in the current sweep
}

func (f *fallbackImporter) before(id string) {
	if f == nil || f.sink == nil || !f.terminal[id] {
		return
	}
	m := filepath.Join(f.markers, id)
	mf, err := os.OpenFile(m, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return // imported before
	}
	if err != nil {
		f.log.Warn("audit fallback import skipped: cannot mark job", "job", id, "error", err)
		return
	}
	_ = mf.Close()
	st, err := audit.ImportJobFallback(f.stateRoot, id, f.sink)
	if err != nil {
		f.log.Warn("audit fallback import failed", "job", id, "error", err)
		return
	}
	if st.Imported > 0 || st.Invalid > 0 || st.Truncated {
		f.log.Info("imported hook audit fallback", "job", id, "records", st.Imported, "invalid", st.Invalid, "truncated", st.Truncated)
	}
}

func (f *fallbackImporter) removed(id string) {
	if f == nil || f.sink == nil {
		return
	}
	if err := os.Remove(filepath.Join(f.markers, id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.log.Warn("remove audit import marker", "job", id, "error", err)
	}
}

// newFallbackImporter makes the marker directory (0700) and returns the importer;
// nil sink (audit off) gives an importer that does nothing.
func newFallbackImporter(stateRoot, markers string, sink func(audit.Record) error, log *slog.Logger) (*fallbackImporter, error) {
	if sink != nil {
		if err := os.MkdirAll(markers, 0o700); err != nil {
			return nil, err
		}
	}
	return &fallbackImporter{stateRoot: stateRoot, markers: markers, sink: sink, log: log, terminal: map[string]bool{}}, nil
}

// sweepJobDirs removes the HOME and state directories of every job that is
// finished or unknown to the store (ADR-0014 §2); a finished job's audit fallback
// is imported first. A store error keeps the directory: losing a live job's HOME
// is worse than keeping a stale one.
func sweepJobDirs(ctx context.Context, dirs *claude.JobDirs, store *job.Store, imp *fallbackImporter, log *slog.Logger) {
	if imp != nil {
		clear(imp.terminal)
	}
	removed, err := dirs.Sweep(func(id string) bool {
		j, err := store.Get(ctx, id)
		if errors.Is(err, job.ErrNotFound) {
			return false
		}
		if err == nil && j.State.Terminal() && imp != nil {
			imp.terminal[id] = true
		}
		return err != nil || !j.State.Terminal()
	}, claude.SweepHooks{Before: imp.before, Removed: imp.removed})
	if err != nil {
		log.Warn("remove job directories", "error", err)
	}
	if len(removed) > 0 {
		log.Debug("removed job directories", "jobs", removed)
	}
}

// jobDirSweeper sweeps once now and then every interval until ctx is done.
func jobDirSweeper(ctx context.Context, every time.Duration, dirs *claude.JobDirs, store *job.Store, imp *fallbackImporter, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		sweepJobDirs(ctx, dirs, store, imp, log)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// insecureSource is what the alert needs from *creds.Materializer.
type insecureSource interface {
	InsecureCount() uint64
	Insecure() map[string]error
}

// insecureWatcher logs an alert, once per change, when the count of insecure run
// copies grows (a job made credential files unsafe and the copy was kept).
type insecureWatcher struct {
	src  insecureSource
	log  *slog.Logger
	last uint64
}

// check logs at error level when the count grew since the last check; it names
// the accounts, never the files' content.
func (w *insecureWatcher) check() {
	n := w.src.InsecureCount()
	if n <= w.last {
		w.last = n
		return
	}
	var accounts []string
	for a := range w.src.Insecure() {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	w.log.Error("ALERT: credential run copy is insecure and was kept (a job tampered with it)",
		"count", n, "new", n-w.last, "accounts", accounts)
	w.last = n
}

func (w *insecureWatcher) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.check()
		}
	}
}
