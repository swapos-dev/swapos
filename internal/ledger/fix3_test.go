package ledger

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// Two Flushes of a job overlap and the first one's write fails: the file the
// second one writes stays counted.
func TestOverlappingFlushesWithAWriteErrorKeepTheCount(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	firstIn, firstGo := make(chan struct{}), make(chan struct{})
	secondQueued, firstDone := make(chan struct{}), make(chan struct{})
	var locks, writes atomic.Int32
	s.beforeLock = func(string) {
		if locks.Add(1) == 2 {
			close(secondQueued)
		}
	}
	s.beforeWrite = func(string) {
		switch writes.Add(1) {
		case 1:
			close(firstIn)
			<-firstGo
		case 2:
			<-firstDone // the failed Flush has settled; nothing is written yet
		}
	}
	var faults atomic.Int32
	s.writeFault = func(string) error {
		if faults.Add(1) == 1 {
			return errors.New("disk full")
		}
		return nil
	}

	feed(s, "j", edit("a", "/r/a"))
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- s.Flush("j") }()
	<-firstIn
	feed(s, "j", edit("b", "/r/b"))
	go func() { second <- s.Flush("j") }()
	<-secondQueued
	close(firstGo)
	if err := <-first; err == nil {
		t.Fatal("the first write should have failed")
	}
	close(firstDone)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path("j")); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.disk) != 1 || !s.disk["j"] {
		t.Errorf("one file in the directory, counted %v", s.disk)
	}
}

// A failed write on its own still gives the reserved slot back.
func TestFailedWriteReleasesTheSlot(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	s.writeFault = func(string) error { return errors.New("disk full") }
	feed(s, "j", edit("a", "/r/a"))
	if err := s.Flush("j"); err == nil {
		t.Fatal("want an error")
	}
	if len(s.disk) != 0 {
		t.Errorf("counted %v without a file", s.disk)
	}
}

// A retried job is followed again while Forget is saving it: what arrives then
// is in no file yet, so the ledger stays.
func TestForgetKeepsALedgerAddedToMeanwhile(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	feed(s, "j", edit("a", "/r/a"))
	s.beforeDrop = func(id string) { feed(s, id, edit("b", "/r/b")) }
	s.Forget("j")
	s.beforeDrop = nil
	if got := s.Get("j"); len(got.FilesChanged) != 2 {
		t.Fatalf("files %v", got.FilesChanged)
	}
	s.Forget("j") // quiet now: saved and dropped
	if len(s.Held()) != 0 {
		t.Errorf("still held: %v", s.Held())
	}
	if got := s.Get("j"); len(got.FilesChanged) != 2 {
		t.Errorf("files on disk %v", got.FilesChanged)
	}
}

// At the cap with nothing to reclaim, the directory is not searched on every
// Flush; a removed file or the passing of time ends the pause.
func TestFailedReclaimIsNotRepeatedAtOnce(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	s.MaxFiles = 1
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	asked := 0
	s.Finished = func(string) bool { asked++; return false }
	feed(s, "first", edit("a", "/r/a"))
	if err := s.Flush("first"); err != nil {
		t.Fatal(err)
	}
	s.Forget("first")
	flushOver := func() {
		t.Helper()
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("over%d", i)
			feed(s, id, edit("a", "/r/a"))
			if err := s.Flush(id); err == nil {
				t.Fatal("the cap was not enforced")
			}
		}
	}
	flushOver()
	flushOver()
	if asked != 1 {
		t.Fatalf("asked about the one file %d times, want 1", asked)
	}
	now = now.Add(reclaimEvery)
	flushOver()
	if asked != 2 {
		t.Fatalf("asked %d times after the pause, want 2", asked)
	}
	if err := s.Remove("first"); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush("over0"); err != nil {
		t.Fatalf("a free slot was not used: %v", err)
	}
	// The pause ended with the removal: the next Flush at the cap searches.
	if err := s.Flush("over1"); err == nil || asked != 3 {
		t.Fatalf("err %v, asked %d times, want 3", err, asked)
	}
}

// Eviction says which ledgers it dropped with something no file holds.
func TestEvictionOfUnsavedStateIsReported(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	feed(s, "saved", edit("a", "/r/a"))
	if err := s.Flush("saved"); err != nil {
		t.Fatal(err)
	}
	feed(s, "open", edit("a", "/r/a"))
	s.Add("open", []byte(assistant(use("t", "Bash", map[string]any{"command": "x"}))), true)
	if err := s.Flush("open"); err != nil { // saved, but the open call is not
		t.Fatal(err)
	}
	s.writeFault = func(string) error { return errors.New("disk full") }
	feed(s, "stuck", edit("a", "/r/a"))
	_ = s.Flush("stuck")
	s.writeFault = nil
	held := func() bool {
		return slices.ContainsFunc(s.Held(), func(id string) bool { return id == "saved" || id == "open" || id == "stuck" })
	}
	// Fillers with only an open call: nothing to save, and as little droppable as
	// "open". Which of those goes is up to the map order, hence the loop.
	for i := 0; held(); i++ {
		if i == 100*maxHeld {
			t.Fatalf("not evicted: %v", s.Held())
		}
		s.Add(fmt.Sprintf("f%d", i), []byte(assistant(use("t", "Bash", map[string]any{"command": "x"}))), true)
	}
	for id, want := range map[string]bool{"saved": false, "open": true, "stuck": true} {
		if got := s.TakeLost(id); got != want {
			t.Errorf("TakeLost(%s) = %v, want %v", id, got, want)
		}
		if s.TakeLost(id) {
			t.Errorf("TakeLost(%s) reported twice", id)
		}
	}
}
