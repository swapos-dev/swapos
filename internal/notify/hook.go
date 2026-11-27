package notify

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/hook"
	"github.com/swapos-dev/swapos/internal/job"
)

// socketTimeout bounds all daemon calls of one hook run; it stays well inside the
// hook budget (ADR-0009 §6).
const socketTimeout = 750 * time.Millisecond

var jobIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Register adds the notifier to the UserPromptSubmit and PostToolUse hooks.
func Register() {
	hook.Register(hook.EventUserPromptSubmit, "notify", Handle)
	hook.Register(hook.EventPostToolUse, "notify", Handle)
}

// Handle gives a running job the new events of its child jobs as additional
// context. It needs SWAPOS_SOCKET, SWAPOS_JOB_ID and SWAPOS_STATE_DIR, which the
// daemon sets for every job; the job socket only lets the job read its own tree.
//
// It never fails: on any error there is no context and no note, and the events
// are tried again at the next hook. A sub-agent's hook is skipped, so the
// notices reach the main agent.
func Handle(ctx context.Context, in *hook.Input) (*hook.Output, error) {
	socket, id, state := os.Getenv("SWAPOS_SOCKET"), os.Getenv(claude.JobIDEnv), os.Getenv("SWAPOS_STATE_DIR")
	if in.AgentID != "" || socket == "" || !jobIDRe.MatchString(id) || !filepath.IsAbs(state) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, socketTimeout)
	defer cancel()
	c := api.NewClient(socket)
	defer c.Close()
	text := deliver(ctx, c, id, filepath.Join(state, "notify", id+".cursor"))
	if text == "" {
		return nil, nil
	}
	return &hook.Output{AdditionalContext: text}, nil
}

// deliver returns the context block for the events after the cursor and moves the
// cursor behind the last one shown, or "" when there is nothing or anything fails.
func deliver(ctx context.Context, c *api.Client, id, path string) string {
	unlock, ok := lockCursor(path)
	if !ok {
		return "" // another hook of this job is delivering, or no usable state dir
	}
	defer unlock()
	cursor := readCursor(path)
	evs, more, err := c.EventsAfter(ctx, id, cursor, job.EvChild)
	if err != nil || len(evs) == 0 {
		return ""
	}
	// What a wake prompt showed is not delivered again. The state dir of a done
	// job is removed, so the cursor alone cannot know: events up to the wake
	// before the latest are old news, and of the latest wake's events exactly
	// those it showed. What it left out is delivered here.
	wakes, _, err := c.EventsAfter(ctx, id, cursor, job.EvWake)
	if err != nil {
		return ""
	}
	floor := cursor
	shown := map[int64]bool{}
	for i, w := range wakes {
		if i < len(wakes)-1 {
			floor = max(floor, field(w.Detail, "upto"))
		}
		for _, n := range idList(w.Detail, "shown") {
			shown[n] = true
		}
	}
	if floor > cursor {
		cursor = floor
		if evs, more, err = c.EventsAfter(ctx, id, cursor, job.EvChild); err != nil {
			return ""
		}
	}
	var items []item
	for {
		for _, e := range evs {
			if !shown[e.ID] {
				items = append(items, item{e.ID, e.At, e.Detail})
			}
		}
		if len(items) > 0 || len(evs) == 0 || more == 0 {
			break
		}
		cursor = evs[len(evs)-1].ID // a whole page was shown already
		if evs, more, err = c.EventsAfter(ctx, id, cursor, job.EvChild); err != nil {
			return ""
		}
	}
	text, n := hookBlock(items, more)
	switch {
	case n < len(items):
		cursor = items[n-1].id
	case len(evs) > 0:
		cursor = evs[len(evs)-1].ID // everything up to here is dealt with
	}
	// Saved first: if it cannot be, showing the events would repeat them at every
	// tool call.
	if writeCursor(path, cursor) != nil {
		return ""
	}
	return text
}
