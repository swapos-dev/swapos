package claude

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

// Retries of a launch that fails must not each make a new session with its own
// directories in the shared store.
func TestFailedLaunchesReuseTheNewSession(t *testing.T) {
	f := newFixture(t)
	ok := f.rt.cfg.Starter
	sessions := func() []string {
		t.Helper()
		ents, err := os.ReadDir(filepath.Join(f.rt.cfg.Store, "file-history"))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range ents {
			out = append(out, e.Name())
		}
		return out
	}
	j := &job.Job{ID: "job1"}
	f.rt.cfg.Starter = failingStarter{}
	for range 3 {
		if err := f.rt.Start(context.Background(), j); err == nil {
			t.Fatal("want an error")
		}
	}
	first := sessions()
	if len(first) != 1 || j.Session != "" {
		t.Fatalf("session dirs %v, job session %q", first, j.Session)
	}

	// A process of an earlier attempt wrote the transcript: the id is used up.
	spec, err := f.rt.cfg.Specs(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.rt.cfg.Store, Slug(spec.Dir), first[0]+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.rt.cfg.Starter = ok
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Session == "" || j.Session == first[0] || len(sessions()) != 2 || !slices.Contains(sessions(), j.Session) {
		t.Fatalf("session %q after %v, dirs %v", j.Session, first, sessions())
	}
	if len(f.rt.fresh) != 0 {
		t.Errorf("a launched session is still reserved: %v", f.rt.fresh)
	}
}

func TestSuccessfulLaunchUsesTheReservedSession(t *testing.T) {
	f := newFixture(t)
	ok := f.rt.cfg.Starter
	j := &job.Job{ID: "job1"}
	f.rt.cfg.Starter = failingStarter{}
	if err := f.rt.Start(context.Background(), j); err == nil {
		t.Fatal("want an error")
	}
	reserved := f.rt.fresh[j.ID].id
	f.rt.cfg.Starter = ok
	if err := f.rt.Start(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if reserved == "" || j.Session != reserved {
		t.Fatalf("session %q, reserved %q", j.Session, reserved)
	}
}
