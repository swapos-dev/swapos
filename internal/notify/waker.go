package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// Defaults and limits of the wake settings (swaposd.yaml, notify).
const (
	DefaultWakeDebounce = 2 * time.Minute
	DefaultMaxWakes     = 10
	MaxWakesLimit       = 100
)

// maxAncestors caps the walk up a job's parent chain.
const maxAncestors = 32

// Store is what the waker reads and writes; *job.Store satisfies it.
type Store interface {
	Get(ctx context.Context, id string) (*job.Job, error)
	Events(ctx context.Context, jobID string) ([]job.Event, error)
	AddEvents(ctx context.Context, events ...job.Event) error
	WakeCandidates(ctx context.Context) ([]string, error)
	NotifyFloor(ctx context.Context) (int64, error)
}

// Resumer re-queues a done job; *supervisor.Supervisor satisfies it.
type Resumer interface {
	Wake(ctx context.Context, id string, e job.Event) error
}

// WakerConfig configures a Waker. MaxWakes 0 means jobs are never woken.
type WakerConfig struct {
	Store    Store
	Clock    clock.Clock
	Debounce time.Duration
	MaxWakes int
	Log      *slog.Logger
	// Ready, when set, reports that the last run of a job is fully cleaned up;
	// until then the job is not woken. With per-job directories this is "both are
	// removed", so a wake never overlaps their sweep (nor the audit import done
	// with it). An error counts as not ready.
	Ready func(jobID string) (bool, error)
}

// Waker is the daemon half of the notifier: it logs notifications and wakes done
// parents. All its state is in the job store, so it survives a restart.
type Waker struct{ cfg WakerConfig }

var _ supervisor.Notifier = (*Waker)(nil)

// NewWaker returns a waker; a nil clock or logger gets a default.
func NewWaker(cfg WakerConfig) *Waker {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Waker{cfg}
}

// Notify logs the event. Delivery works from the stored events (the parent's
// hook, Tick, the notifications route), so nothing can be lost here.
func (w *Waker) Notify(_ context.Context, parentID string, e job.Event) error {
	w.cfg.Log.Info("job event", "job", e.JobID, "parent", parentID, "kind", e.Kind, "detail", e.Detail)
	return nil
}

// Tick is the parent watchdog (ADR-0006 §4): every done job with a final or
// overrun child event that no wake covered yet is resumed once the debounce has
// passed, up to MaxWakes times. A job below a cancelled or failed ancestor is
// never woken, one below a paused ancestor not until that is resumed. Call it on
// the goroutine that ticks the supervisor.
func (w *Waker) Tick(ctx context.Context, r Resumer) error {
	ids, err := w.cfg.Store.WakeCandidates(ctx)
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	floor, err := w.cfg.Store.NotifyFloor(ctx)
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	var errs []error
	for _, id := range ids {
		if err := w.consider(ctx, r, id, floor); err != nil {
			errs = append(errs, fmt.Errorf("notify: job %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (w *Waker) consider(ctx context.Context, r Resumer, id string, floor int64) error {
	j, err := w.cfg.Store.Get(ctx, id)
	if err != nil {
		return err
	}
	// Without a session a start would run the original prompt again.
	if j.State != job.Done || j.Session == "" {
		return nil
	}
	evs, err := w.cfg.Store.Events(ctx, id)
	if err != nil {
		return err
	}
	from, wakes := floor, 0
	for _, e := range evs {
		if e.Kind == job.EvWake {
			wakes++
		}
		if e.Kind == job.EvWake || e.Kind == job.EvWakeCapped || e.Kind == job.EvWakeSuppressed {
			from = max(from, field(e.Detail, "upto"))
		}
	}
	var items []item    // uncovered child events
	var first time.Time // oldest uncovered final event
	for _, e := range evs {
		if e.Kind != job.EvChild || e.ID <= from {
			continue
		}
		items = append(items, item{e.ID, e.At, e.Detail})
		if first.IsZero() && final(id, e.Detail) {
			first = e.At
		}
	}
	if first.IsZero() {
		return nil
	}
	// Counted from the oldest event, so a stream of children cannot put the wake
	// off for ever; and never sooner than the debounce after the parent finished.
	if j.FinishedAt.After(first) {
		first = j.FinishedAt
	}
	now := w.cfg.Clock.Now()
	if now.Sub(first) < w.cfg.Debounce {
		return nil
	}
	upto := items[len(items)-1].id
	stopped, paused, err := w.ancestors(ctx, j)
	if err != nil {
		return err // unknown means no wake; tried again at the next tick
	}
	if stopped != nil {
		w.cfg.Log.Info("job not woken: an ancestor was stopped", "job", id, "ancestor", stopped.ID, "state", stopped.State)
		return w.cfg.Store.AddEvents(ctx, job.Event{JobID: id, At: now, Kind: job.EvWakeSuppressed,
			Detail: fmt.Sprintf("upto=%d ancestor=%s state=%s", upto, stopped.ID, stopped.State)})
	}
	if paused {
		return nil // nothing recorded: it can wake once the ancestor is resumed
	}
	if wakes >= w.cfg.MaxWakes {
		w.cfg.Log.Warn("job not woken: wake limit reached", "job", id, "max_wakes", w.cfg.MaxWakes)
		return w.cfg.Store.AddEvents(ctx, job.Event{JobID: id, At: now, Kind: job.EvWakeCapped,
			Detail: fmt.Sprintf("upto=%d max_wakes=%d", upto, w.cfg.MaxWakes)})
	}
	if w.cfg.Ready != nil {
		if ready, err := w.cfg.Ready(id); err != nil || !ready {
			return err
		}
	}
	// Rendering is deterministic: Prompt shows exactly these events.
	_, shown := wakePrompt(id, items)
	err = r.Wake(ctx, id, job.Event{JobID: id, At: now, Kind: job.EvWake,
		Detail: fmt.Sprintf("upto=%d from=%d wake=%d/%d shown=%s", upto, from, wakes+1, w.cfg.MaxWakes, joinIDs(shown))})
	if errors.Is(err, supervisor.ErrInvalidState) {
		return nil // no longer done
	}
	if err == nil {
		w.cfg.Log.Info("woke parent job", "job", id, "wake", wakes+1, "max_wakes", w.cfg.MaxWakes)
	}
	return err
}

// Prompt returns the continuation prompt of a job whose last wake has not started
// a run yet, else "".
func (w *Waker) Prompt(jobID string) string {
	evs, err := w.cfg.Store.Events(context.Background(), jobID)
	if err != nil {
		w.cfg.Log.Warn("wake prompt", "job", jobID, "error", err)
		return ""
	}
	var wake *job.Event
	for i, e := range evs {
		switch e.Kind {
		case job.EvWake:
			wake = &evs[i]
		case job.EvState:
			if to, ok := job.TransitionTarget(e.Detail); ok && to == job.Running {
				wake = nil
			}
		}
	}
	if wake == nil {
		return ""
	}
	from, upto := field(wake.Detail, "from"), field(wake.Detail, "upto")
	var items []item
	for _, e := range evs {
		if e.Kind == job.EvChild && e.ID > from && e.ID <= upto {
			items = append(items, item{e.ID, e.At, e.Detail})
		}
	}
	if len(items) == 0 {
		return ""
	}
	prompt, _ := wakePrompt(jobID, items)
	return prompt
}

// ancestors walks up the parent chain of j. stopped is the nearest cancelled or
// failed ancestor, or nil; paused says one is paused. A lookup error, a cycle or
// a chain longer than maxAncestors is an error.
func (w *Waker) ancestors(ctx context.Context, j *job.Job) (stopped *job.Job, paused bool, err error) {
	seen := map[string]bool{j.ID: true}
	for id := j.ParentID; id != ""; {
		if seen[id] || len(seen) > maxAncestors {
			return nil, false, errors.New("the parent chain is cyclic or too deep")
		}
		seen[id] = true
		a, err := w.cfg.Store.Get(ctx, id)
		if err != nil {
			return nil, false, fmt.Errorf("ancestor %s: %w", id, err)
		}
		switch a.State {
		case job.Cancelled, job.Failed:
			return a, false, nil
		case job.Paused:
			paused = true
		}
		id = a.ParentID
	}
	return nil, paused, nil
}

// joinIDs writes event ids as the value of a key=value field.
func joinIDs(ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(s, ",")
}

// idList reads the ids of key=<id,…> in a space-separated detail.
func idList(detail, key string) []int64 {
	var out []int64
	for _, f := range strings.Fields(detail) {
		if v, ok := strings.CutPrefix(f, key+"="); ok {
			for _, s := range strings.Split(v, ",") {
				if n, err := strconv.ParseInt(s, 10, 64); err == nil {
					out = append(out, n)
				}
			}
		}
	}
	return out
}

// field returns the number of key=value in a space-separated detail, 0 if none.
func field(detail, key string) int64 {
	for _, f := range strings.Fields(detail) {
		if v, ok := strings.CutPrefix(f, key+"="); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}
