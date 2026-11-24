package claude

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/swapos-dev/swapos/internal/job"
)

// The probe is wired from the runtime: Locate = Transcript, Alive, Stats.
func TestProbeWiredToRuntime(t *testing.T) {
	store := t.TempDir()
	rt := NewRuntime(RuntimeConfig{
		Specs: func(string) (RunSpec, error) { return RunSpec{Dir: "/work/my.proj"}, nil },
		Store: store,
	})
	p := NewProbe(ProbeConfig{
		Locate: rt.Transcript,
		Alive:  func(j *job.Job) (bool, error) { return rt.Alive(j), nil },
		Stats:  rt.Stats,
	})
	j := &job.Job{ID: "w1"}
	if _, err := rt.Transcript(j); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no session: err = %v", err)
	}
	if o, err := p.Observe(t.Context(), j); err != nil || o.ProcessAlive {
		t.Fatalf("observe = %+v, %v", o, err)
	}
	j.Session = "11111111-2222-4333-8444-555555555555"
	got, err := rt.Transcript(j)
	want := filepath.Join(store, "-work-my-proj", j.Session+".jsonl")
	if err != nil || got != want {
		t.Fatalf("Transcript = %q, %v; want %q", got, err, want)
	}
}
