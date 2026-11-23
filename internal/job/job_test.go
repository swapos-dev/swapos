package job

import (
	"testing"
	"time"
)

func TestTransition(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	j := &Job{ID: "a", State: Queued}

	if _, err := j.Transition(Done, "skip", now); err == nil {
		t.Fatal("queued → done must be rejected")
	}
	ev, err := j.Transition(Running, "start", now)
	if err != nil {
		t.Fatal(err)
	}
	if !j.StartedAt.Equal(now) || ev.Kind != EvState || ev.JobID != "a" {
		t.Fatalf("unexpected job/event after start: %+v %+v", j, ev)
	}
	later := now.Add(time.Hour)
	if _, err := j.Transition(Done, "ok", later); err != nil {
		t.Fatal(err)
	}
	if !j.FinishedAt.Equal(later) || !j.State.Terminal() {
		t.Fatalf("done must be terminal with FinishedAt set: %+v", j)
	}
	if _, err := j.Transition(Running, "again", later); err == nil {
		t.Fatal("terminal job must not leave its state")
	}
}
