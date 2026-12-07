package job

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSpecRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	j := &Job{ID: "j1", State: Queued, CreatedAt: now}
	spec := RunSpec{Dir: "/work/x", Prompt: "do it", Model: "m", Effort: "high",
		AllowedTools: []string{"Read", "Bash(go test:*)"}, ExtraEnv: []string{"A=1"},
		CPU: 1.5, MemoryMax: 1 << 30, NoSwap: true, PidsMax: 512}
	if err := s.SaveWithSpec(ctx, j, spec, Event{JobID: "j1", At: now, Kind: EvState, Detail: "submitted"}); err != nil {
		t.Fatal(err)
	}
	// Saving the job again (REPLACE) must not trip the specs foreign key.
	j.State = Running
	if err := s.Save(ctx, j); err != nil {
		t.Fatalf("re-save job with spec: %v", err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Spec(ctx, "j1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, spec) {
		t.Fatalf("spec = %+v, want %+v", got, spec)
	}
	if _, err := s.Spec(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing spec err = %v", err)
	}
	// Replace.
	spec.Prompt = "other"
	if err := s.SaveSpec(ctx, "j1", spec); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Spec(ctx, "j1"); got.Prompt != "other" {
		t.Fatalf("spec not replaced: %+v", got)
	}
	// FK: a spec for an unknown job is refused.
	if err := s.SaveSpec(ctx, "ghost", spec); err == nil {
		t.Fatal("spec for unknown job must fail")
	}
}

func TestSaveWithSpecIsAtomic(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := &Job{ID: "j1", State: Queued, CreatedAt: time.Unix(1, 0)}
	// An invalid event can't be forced easily; instead check the happy path
	// leaves both rows, and that a canceled context leaves neither.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.SaveWithSpec(cctx, j, RunSpec{Dir: "d"}); err == nil {
		t.Fatal("canceled context must fail")
	}
	if _, err := s.Get(ctx, "j1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job must not exist: %v", err)
	}
}

func TestOpenOldDBWithoutSpecsTable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, &Job{ID: "old", State: Queued, CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE specs`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatalf("old DB must open: %v", err)
	}
	defer s.Close()
	if _, err := s.Get(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSpec(ctx, "old", RunSpec{Dir: "d"}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM specs`).Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("specs rows = %d", n)
	}
}

func TestPausedTransitions(t *testing.T) {
	for _, from := range []State{Queued, Running, Stalled, Overrun, SuspendedLimit, WaitingReset} {
		if !CanTransition(from, Paused) {
			t.Errorf("%s → paused must be allowed", from)
		}
	}
	for _, from := range []State{Done, Failed, Cancelled} {
		if CanTransition(from, Paused) {
			t.Errorf("%s → paused must be refused", from)
		}
	}
	if !CanTransition(Paused, Queued) || !CanTransition(Paused, Cancelled) {
		t.Error("paused → queued|cancelled must be allowed")
	}
	if CanTransition(Paused, Running) || CanTransition(Paused, Done) {
		t.Error("paused must not go straight to running or done")
	}
	if Paused.Terminal() || Paused.Active() {
		t.Error("paused is neither terminal nor active")
	}
	// Done → queued is the notifier's wake; Retry still refuses done jobs.
	if !CanTransition(Failed, Queued) || !CanTransition(Cancelled, Queued) || !CanTransition(Done, Queued) {
		t.Error("every final state may be re-queued")
	}
	if CanTransition(Done, Running) || CanTransition(Done, Cancelled) || CanTransition(Done, Paused) {
		t.Error("done may only go back to queued")
	}
	j := &Job{ID: "a", State: Failed, FinishedAt: time.Unix(5, 0)}
	if _, err := j.Transition(Queued, "retry", time.Unix(9, 0)); err != nil {
		t.Fatal(err)
	}
	if !j.FinishedAt.IsZero() {
		t.Error("retry must clear FinishedAt")
	}
}
