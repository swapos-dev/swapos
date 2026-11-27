package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

func TestInstanceLockIsExclusive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	release, err := lockInstance(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockInstance(dir); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second lock = %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, lockFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file: %v %v", fi, err)
	}
	release()
	again, err := lockInstance(dir)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	again()
}

func TestInstanceLockRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, filepath.Join(dir, lockFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := lockInstance(dir); err == nil {
		t.Fatal("a symlink must be refused")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("the symlink was followed: %v", err)
	}
}

// A second daemon on the same state_dir stops before it opens the job store, the
// account pool or Reconcile.
func TestRunRefusesASecondDaemon(t *testing.T) {
	work := t.TempDir()
	c := Defaults()
	cfg := &c
	cfg.StateDir, cfg.Socket = filepath.Join(work, "state"), filepath.Join(work, "s.sock")
	cfg.ClaudeBinary, _ = fakeClaude(t, work, 0)
	cfg.SwaposBinary, cfg.CgroupRoot = "/usr/bin/swapos", CgroupOff
	cfg.AccountsFile = filepath.Join(work, "no-accounts.yaml")
	if err := cfg.resolve(); err != nil {
		t.Fatal(err)
	}
	release, err := lockInstance(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("Run = %v", err)
	}
	ents, err := os.ReadDir(cfg.StateDir)
	if err != nil || len(ents) != 1 {
		t.Fatalf("the second daemon touched the state dir: %v %v", ents, err)
	}
}

// A sweep skipped because a job cgroup was populated runs on a later tick.
func TestSkippedLeftoverSweepIsRetried(t *testing.T) {
	e := newLeftoverEnv(t)
	e.leaveCopyBehind(t)
	marker := filepath.Join(e.runDir, "a", "config", "left-by-the-old-daemon")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var busy atomic.Bool
	busy.Store(true)
	var checks atomic.Int32
	populated := func(*Config) (bool, bool, error) { checks.Add(1); return busy.Load(), true, nil }
	mat := e.mat()
	skipped := sweepLeftoverRunCopies(context.Background(), mat, e.cfg, e.uid, populated, e.logger())
	if len(skipped) != 1 || skipped[0] != "a" {
		t.Fatalf("skipped = %v", skipped)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		defer close(done)
		retryLeftoverSweep(ctx, time.Millisecond, mat, e.cfg, e.uid, populated, log, skipped)
	}()
	for checks.Load() < 4 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if _, err := os.Lstat(marker); err != nil {
		t.Fatalf("swept while a cgroup was populated: %v", err)
	}
	busy.Store(false)
	<-done
	if ctx.Err() != nil {
		t.Fatal("the retry did not finish")
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("leftover copy not swept: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.runDir, "a", "config", ".credentials.json")); err != nil {
		t.Fatalf("the account must be materialized again: %v", err)
	}
}

func TestAccountPoolRetriesASkippedSweep(t *testing.T) {
	work := t.TempDir()
	file, credDir, runDir := poolFiles(t, work, matYAML, "a")
	// A fake cgroup root with one populated job group.
	root := filepath.Join(work, "cgroups")
	events := filepath.Join(root, "job1", "cgroup.events")
	if err := os.MkdirAll(filepath.Dir(events), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(events, []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{AccountsFile: file, CredentialsDir: credDir, AccountsRunDir: runDir,
		StateDir: filepath.Join(work, "state"), CgroupRoot: root, Tick: 5 * time.Millisecond}
	marker := filepath.Join(runDir, "a", "config", "left-by-the-old-daemon")
	if cfgJobUID(cfg) >= 0 {
		t.Skip("job user configured")
	}
	old := (&leftoverEnv{credDir: credDir, runDir: runDir}).mat()
	if _, _, err := old.Acquire(context.Background(), "a", -1); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := job.Open(filepath.Join(work, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ap, err := newAccountPool(ctx, cfg, st, log)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); ap.stop(log) })
	if _, err := os.Lstat(marker); err != nil {
		t.Fatalf("swept at start while a cgroup was populated: %v", err)
	}
	if err := os.WriteFile(events, []byte("populated 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Lstat(marker); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the skipped sweep was not retried")
		}
	}
}
