//go:build unix

package claude

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// openPromptly runs openUnder and fails the test if it blocks. fifo is opened
// for writing at cleanup so a stuck open ends with the test.
func openPromptly(t *testing.T, store, path, fifo string) error {
	t.Helper()
	if fifo != "" {
		t.Cleanup(func() {
			if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				f.Close()
			}
		})
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := openUnder(store, path)
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("openUnder blocked")
		return nil
	}
}

func TestOpenUnderFIFOAsDirectory(t *testing.T) {
	store := t.TempDir()
	fifo := filepath.Join(store, "slug")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	if err := openPromptly(t, store, filepath.Join(fifo, "s.jsonl"), fifo); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("err = %v", err)
	}
	// listing it as a directory does not block either
	done := make(chan error, 1)
	go func() { _, err := openDir(store, fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO listed as a directory")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("openDir blocked")
	}
}

// os.Root follows a link that stays inside it: openUnder must not.
func TestOpenUnderRefusesLinksInsideTheStore(t *testing.T) {
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "victim"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "victim", "s.jsonl"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("s.jsonl", filepath.Join(store, "victim", "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("victim", filepath.Join(store, "slug")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"victim/link.jsonl", "slug/s.jsonl"} {
		if err := openPromptly(t, store, filepath.Join(store, p), ""); !errors.Is(err, ErrNotRegular) {
			t.Errorf("%s: err = %v", p, err)
		}
	}
	if err := openPromptly(t, store, filepath.Join(store, "victim", "s.jsonl"), ""); err != nil {
		t.Errorf("regular file: %v", err)
	}
	for _, p := range []string{"victim/none.jsonl", "none/s.jsonl"} {
		if err := openPromptly(t, store, filepath.Join(store, p), ""); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: err = %v", p, err)
		}
	}
}

func TestOpenTranscriptWithoutStoreFails(t *testing.T) {
	rt := NewRuntime(RuntimeConfig{Specs: func(string) (RunSpec, error) { return RunSpec{Dir: "/w"}, nil }})
	f, _, err := rt.OpenTranscript(&job.Job{ID: "j", Session: "s"})
	if err == nil {
		f.Close()
	}
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}

// A handoff brief goes into the next session's prompt: it must not be built from
// a file the job linked into place.
func TestHandoffRefusesSymlinkedProjectDir(t *testing.T) {
	f := newFixture(t)
	j := &job.Job{ID: "job-h", Session: "sess"}
	path, err := f.rt.Transcript(j)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "sess.jsonl"), []byte(taskLine("OUTSIDE TASK")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	brief, err := f.rt.buildBrief(context.Background(), j, "sess", path)
	if err == nil || strings.Contains(brief, "OUTSIDE TASK") {
		t.Fatalf("brief = %q, err = %v", brief, err)
	}
}
