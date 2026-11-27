package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

// waitingOnChild is the probe's "waiting on a child" input: such a job is not
// stalled however quiet it is (ADR-0006); max_runtime still applies. A job waits
// while a direct child is not in a final state, and for one stall_after (its
// own, else defaultStall) after a child finished: that quiet time was spent
// waiting, and the job needs a moment to act on the result. When the children
// cannot be read the job counts as not waiting.
func waitingOnChild(store *job.Store, clk clock.Clock, defaultStall time.Duration, log *slog.Logger) func(*job.Job) bool {
	return func(j *job.Job) bool {
		kids, err := store.Children(context.Background(), j.ID)
		if err != nil {
			log.Warn("cannot read the children of a job", "job", j.ID, "error", err)
			return false
		}
		grace := j.StallAfter
		if grace <= 0 {
			grace = defaultStall
		}
		now := clk.Now()
		for _, k := range kids {
			if !k.State.Terminal() || now.Sub(k.FinishedAt) < grace {
				return true
			}
		}
		return false
	}
}
