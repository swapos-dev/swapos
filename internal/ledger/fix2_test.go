package ledger

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Round 2, finding 1: answered calls must not grow the order list.
func TestPendOrderBoundedWithAnsweredCalls(t *testing.T) {
	l := New("j")
	for i := 0; i < 10*maxPending; i++ {
		id := fmt.Sprintf("t%d", i)
		l.Add([]byte(assistant(use(id, "Bash", map[string]any{"command": "true"}))), true)
		l.Add([]byte(user(result(id, "ok", false))), true)
		if len(l.pendOrder) > 2*maxPending {
			t.Fatalf("after %d answered calls: pending %d, pendOrder %d", i+1, len(l.pending), len(l.pendOrder))
		}
	}
	// One id opened, answered and reopened again and again, beside a call that stays open.
	l.Add([]byte(assistant(use("open", "Bash", map[string]any{"command": "sleep"}))), true)
	for i := 0; i < 10*maxPending; i++ {
		l.Add([]byte(assistant(use("same", "Bash", map[string]any{"command": "true"}))), true)
		l.Add([]byte(user(result("same", "ok", false))), true)
		if len(l.pendOrder) > 2*maxPending {
			t.Fatalf("reused id: pendOrder %d", len(l.pendOrder))
		}
	}
	l.compactOrder()
	if len(l.pendOrder) != 1 || l.pendOrder[0] != "open" {
		t.Errorf("order = %v", l.pendOrder)
	}
}

// Round 2, finding 2c: at the cap the oldest finished job's file makes room.
func TestCapReclaimsOldestFinished(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	s.MaxFiles = 3
	for i, id := range []string{"running", "done-old", "done-new"} {
		feed(s, id, edit("a", "/r/a"))
		if err := s.Flush(id); err != nil {
			t.Fatal(err)
		}
		s.Forget(id)
		at := time.Now().Add(time.Duration(i-10) * time.Hour) // "running" is the oldest file
		if err := os.Chtimes(filepath.Join(dir, id+".json"), at, at); err != nil {
			t.Fatal(err)
		}
	}
	s.Finished = func(id string) bool { return id != "running" && id != "next" && id != "last" }
	feed(s, "next", edit("a", "/r/a"))
	if err := s.Flush("next"); err != nil {
		t.Fatalf("not persisted although finished ledgers exist: %v", err)
	}
	exists := func(id string) bool { _, err := os.Stat(filepath.Join(dir, id+".json")); return err == nil }
	if !exists("running") || exists("done-old") || !exists("done-new") || !exists("next") {
		t.Errorf("running %v done-old %v done-new %v next %v", exists("running"), exists("done-old"), exists("done-new"), exists("next"))
	}
	feed(s, "last", edit("a", "/r/a"))
	if err := s.Flush("last"); err != nil {
		t.Fatal(err)
	}
	// Nothing finished is left: now, and only now, refuse.
	feed(s, "over", edit("a", "/r/a"))
	s.Finished = func(string) bool { return false }
	if err := s.Flush("over"); err == nil || exists("over") {
		t.Errorf("cap not enforced: %v", err)
	}
	if len(s.disk) != 3 {
		t.Errorf("count %d", len(s.disk))
	}
}

// Round 2, finding 2d: ledgers that cannot be persisted are neither pinned past
// maxHeld nor reported on every observe.
func TestUnpersistableLedgersAreEvictedAndReportedOnce(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	s.MaxFiles = 1
	reports := map[string]int{}
	s.OnError = func(id string, _ error) { reports[id]++ }
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("j%d", i)
		feed(s, id, edit("a", "/r/a"))
		// A call left open must not pin it either.
		s.Add(id, []byte(assistant(use("open", "Bash", map[string]any{"command": "x"}))), true)
		_ = s.Flush(id)
		_ = s.Flush(id) // the next observe
	}
	if len(s.jobs) > maxHeld {
		t.Errorf("%d ledgers held, cap %d", len(s.jobs), maxHeld)
	}
	for id, n := range reports {
		if n != 1 {
			t.Fatalf("job %s reported %d times", id, n)
		}
	}
	if len(reports) != 999 {
		t.Errorf("%d jobs reported", len(reports))
	}
}

// Saved ledgers with open calls cannot pin memory either.
func TestSavedLedgersWithOpenCallsAreBounded(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	for i := 0; i < 3*maxHeld; i++ {
		id := fmt.Sprintf("j%d", i)
		feed(s, id, edit("a", "/r/a"))
		s.Add(id, []byte(assistant(use("open", "Bash", map[string]any{"command": "x"}))), true)
		if err := s.Flush(id); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.jobs) > maxHeld {
		t.Errorf("%d held", len(s.jobs))
	}
}

// blockOnce makes the first write of job id wait; it returns "entered" and "release".
func blockOnce(hook *func(string), id string) (<-chan struct{}, func()) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	*hook = func(got string) {
		if got == id {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}
	return entered, func() { close(release) }
}

// Round 2, finding 3: an entry being written is neither evicted nor forgotten.
func TestInFlightWriteKeepsEntry(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	entered, release := blockOnce(&s.beforeWrite, "slow")
	feed(s, "slow", edit("a", "/r/a"))
	done := make(chan error, 1)
	go func() { done <- s.Flush("slow") }()
	<-entered
	held := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.jobs["slow"] != nil
	}
	for i := 0; i < 2*maxHeld; i++ { // eviction pressure
		id := fmt.Sprintf("j%d", i)
		feed(s, id, edit("a", "/r/a"))
		if err := s.Flush(id); err != nil {
			t.Fatal(err)
		}
	}
	if !held() {
		t.Error("evicted while its write was in flight")
	}
	s.Forget("slow")
	if !held() {
		t.Error("forgotten while its write was in flight")
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if held() {
		t.Error("the deferred Forget was lost")
	}
}

// Round 2, finding 4: a Flush that has not taken the job lock yet cannot recreate
// a removed file.
func TestRemoveBeatsPendingFlush(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	entered, release := blockOnce(&s.beforeLock, "j")
	feed(s, "j", edit("a", "/r/a"))
	done := make(chan error, 1)
	go func() { done <- s.Flush("j") }()
	<-entered
	if err := s.Remove("j"); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "j.json")); err == nil {
		t.Error("Flush recreated the removed file")
	}
	if len(s.disk) != 0 || len(s.jobs) != 0 {
		t.Errorf("disk %v, held %d", s.disk, len(s.jobs))
	}
}

// Round 2, finding 4: a file written while Prune runs stays counted.
func TestPruneKeepsCountOfConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	feed(s, "old", edit("a", "/r/a"))
	_ = s.Flush("old")
	s.Forget("old")
	s.Prune(func(string, time.Time) bool { // runs after the directory was listed
		feed(s, "during", edit("a", "/r/a"))
		if err := s.Flush("during"); err != nil {
			t.Error(err)
		}
		return false
	})
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || len(s.disk) != 1 || !s.disk["during"] {
		t.Errorf("%d files, counted %v", len(ents), s.disk)
	}
}

// Round 2, finding 5: dropped runes do not split a tilde run.
func TestTildeRunAcrossDroppedRunes(t *testing.T) {
	for in, want := range map[string]string{
		"~~​~~\x01~":    "~~",
		"~\xff~~~":     "~~",
		"~~ ~~~":        "~~ ~~",
		"~~a~~~":        "~~a~~",
		"~/x ~‮~\x00~y": "~/x ~~y",
	} {
		if got := Clean(in, 100); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}
