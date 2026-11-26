package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/ledger"
)

const ledgerLine = `{"type":"assistant","message":{"model":"m","content":[{"type":"text","text":"hi"}]}}`

func ledgerFixture(t *testing.T, states map[string]job.State, finished time.Time) (*job.Store, *ledger.Store) {
	t.Helper()
	jobs, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { jobs.Close() })
	ls, err := ledger.NewStore(filepath.Join(t.TempDir(), "ledger"))
	if err != nil {
		t.Fatal(err)
	}
	for id, st := range states {
		j := &job.Job{ID: id, State: st, CreatedAt: finished}
		if st.Terminal() {
			j.FinishedAt = finished
		}
		if err := jobs.Save(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		ls.Add(id, []byte(ledgerLine), true)
		if err := ls.Flush(id); err != nil {
			t.Fatal(err)
		}
	}
	return jobs, ls
}

var allLedgerStates = map[string]job.State{
	"done": job.Done, "failed": job.Failed, "cancelled": job.Cancelled,
	"running": job.Running, "waiting": job.WaitingReset, "paused": job.Paused,
}

// The running daemon forgets the ledgers of jobs that reached a terminal state.
func TestLedgerHousekeeperForgetsFinishedJobs(t *testing.T) {
	jobs, ls := ledgerFixture(t, allLedgerStates, time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ledgerHousekeeper(ctx, 5*time.Millisecond, ls, jobs, DefaultLedgerRetention, ls.Forget, slog.New(slog.DiscardHandler))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(ls.Held()) != 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-stopped
	held := map[string]bool{}
	for _, id := range ls.Held() {
		held[id] = true
	}
	if len(held) != 3 || !held["running"] || !held["waiting"] || !held["paused"] {
		t.Errorf("held = %v", held)
	}
	// The files stay for `job show` and a retry.
	if ls.Get("done").Empty() {
		t.Error("the finished job's ledger file is gone")
	}
}

func TestLedgerKeepAppliesRetention(t *testing.T) {
	end := time.Now()
	states := map[string]job.State{}
	for k, v := range allLedgerStates {
		states[k] = v
	}
	jobs, ls := ledgerFixture(t, states, end)
	ls2, err := ledger.NewStore(ls.Dir()) // nothing held
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ls.Dir(), "unknown.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := func(d time.Duration) func() time.Time { return func() time.Time { return end.Add(d) } }
	if n := ls2.Prune(ledgerKeep(jobs, 48*time.Hour, at(47*time.Hour))); n != 1 { // only the unknown job
		t.Errorf("pruned %d inside the retention", n)
	}
	if n := ls2.Prune(ledgerKeep(jobs, 48*time.Hour, at(49*time.Hour))); n != 3 {
		t.Errorf("pruned %d past the retention, want the 3 terminal ones", n)
	}
	for id, st := range states {
		if _, err := os.Stat(filepath.Join(ls.Dir(), id+".json")); (err == nil) == st.Terminal() {
			t.Errorf("%s (%s): file exists = %v", id, st, err == nil)
		}
	}
}

// A file written after the job ended counts as the last update.
func TestLedgerKeepUsesLaterOfEndAndWrite(t *testing.T) {
	end := time.Now().Add(-100 * time.Hour)
	jobs, _ := ledgerFixture(t, map[string]job.State{"done": job.Done}, end)
	keep := ledgerKeep(jobs, 48*time.Hour, time.Now)
	if !keep("done", time.Now()) || keep("done", end) {
		t.Error("retention must count from the later of job end and file write")
	}
}

func TestLedgerFinished(t *testing.T) {
	jobs, _ := ledgerFixture(t, allLedgerStates, time.Now())
	f := ledgerFinished(jobs)
	for id, st := range allLedgerStates {
		if f(id) != st.Terminal() {
			t.Errorf("%s: finished = %v", id, f(id))
		}
	}
	if !f("gone") {
		t.Error("a job that no longer exists is finished")
	}
}

func TestLedgerRetentionConfig(t *testing.T) {
	load := func(body string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("state_dir: /var/lib/x\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p, true)
	}
	c, err := load("")
	if err != nil || c.ledgerRetention() != 30*24*time.Hour {
		t.Fatalf("default: %v %v", c, err)
	}
	if c, err = load("ledger:\n  retention: 72h\n"); err != nil || c.ledgerRetention() != 72*time.Hour {
		t.Fatalf("set: %v", err)
	}
	if _, err = load("ledger:\n  retention: -1h\n"); err == nil {
		t.Error("negative retention accepted")
	}
}
