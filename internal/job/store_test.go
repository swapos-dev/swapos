package job

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestStorePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	now := time.Unix(1_800_000_000, 0).UTC()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{ID: "j1", ParentID: "p", Project: "demo", State: Queued, CreatedAt: now,
		ExpectedDuration: 90 * time.Minute, ResetAt: now.Add(time.Hour), ExpectedNotified: true}
	ev, err := j.Transition(Running, "start", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, j, ev); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Get(ctx, "j1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != Running || got.ExpectedDuration != 90*time.Minute || !got.StartedAt.Equal(now) ||
		!got.ResetAt.Equal(now.Add(time.Hour)) || !got.ExpectedNotified || got.ParentID != "p" {
		t.Fatalf("job not restored: %+v", got)
	}
	evs, err := s.Events(ctx, "j1")
	if err != nil || len(evs) != 1 || evs[0].Kind != EvState {
		t.Fatalf("events not restored: %v %+v", err, evs)
	}
	kids, err := s.Children(ctx, "p")
	if err != nil || len(kids) != 1 {
		t.Fatalf("children: %v %d", err, len(kids))
	}
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	running, err := s.List(ctx, Running, Stalled)
	if err != nil || len(running) != 1 {
		t.Fatalf("list: %v %d", err, len(running))
	}
}
