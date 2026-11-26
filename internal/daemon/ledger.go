package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/ledger"
)

// DefaultLedgerRetention is how long the task ledger of a finished job is kept.
const DefaultLedgerRetention = 30 * 24 * time.Hour

const ledgerPruneEvery = time.Hour

// jobGetter is the part of the job store the ledger housekeeping reads.
type jobGetter interface {
	Get(ctx context.Context, id string) (*job.Job, error)
}

// ledgerFinished reports whether a job is gone or in a terminal state. A store
// error other than "not found" counts as not finished: the ledger is kept.
func ledgerFinished(jobs jobGetter) func(id string) bool {
	return func(id string) bool {
		j, err := jobs.Get(context.Background(), id)
		if err != nil {
			return errors.Is(err, job.ErrNotFound)
		}
		return j.State.Terminal()
	}
}

// ledgerKeep is the keep function of ledger.Store.Prune: a ledger goes when its
// job no longer exists, or is terminal and neither the job's end nor the file's
// last write is younger than retention.
func ledgerKeep(jobs jobGetter, retention time.Duration, now func() time.Time) func(string, time.Time) bool {
	return func(id string, modTime time.Time) bool {
		j, err := jobs.Get(context.Background(), id)
		if err != nil {
			return !errors.Is(err, job.ErrNotFound)
		}
		if !j.State.Terminal() {
			return true
		}
		last := modTime
		if j.FinishedAt.After(last) {
			last = j.FinishedAt
		}
		return now().Sub(last) <= retention
	}
}

// forgetFinished drops the in-memory ledger (and probe state, through forget) of
// every held job that is finished. A retried job loads its ledger again.
func forgetFinished(s *ledger.Store, finished func(string) bool, forget func(string)) {
	for _, id := range s.Held() {
		if finished(id) {
			forget(id)
		}
	}
}

// ledgerHousekeeper forgets finished jobs every tick and prunes the ledger
// directory at start and then hourly, until ctx is done.
func ledgerHousekeeper(ctx context.Context, tick time.Duration, s *ledger.Store, jobs jobGetter,
	retention time.Duration, forget func(string), log *slog.Logger) {
	keep := ledgerKeep(jobs, retention, time.Now)
	prune := func() {
		if n := s.Prune(keep); n > 0 {
			log.Info("task ledger: removed old files", "count", n)
		}
	}
	prune()
	forgetTick := time.NewTicker(tick)
	defer forgetTick.Stop()
	pruneTick := time.NewTicker(ledgerPruneEvery)
	defer pruneTick.Stop()
	finished := ledgerFinished(jobs)
	for {
		select {
		case <-ctx.Done():
			return
		case <-forgetTick.C:
			forgetFinished(s, finished, forget)
		case <-pruneTick.C:
			prune()
		}
	}
}
