package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
)

func stubHardlinks(t *testing.T, err error) {
	t.Helper()
	old := checkHardlinks
	checkHardlinks = func() error { return err }
	t.Cleanup(func() { checkHardlinks = old })
}

// --- protected_hardlinks ------------------------------------------------------

func TestJobUserRefusedWithoutProtectedHardlinks(t *testing.T) {
	asRoot(t, os.Getuid())
	fakeUsers(t, user.User{Uid: "4242421", Gid: "4242422", Username: "swapos-job"})
	stubHardlinks(t, errors.New(`creds: fs.protected_hardlinks is "0", want 1`))
	c := Defaults()
	c.JobUser = "swapos-job"
	_, err := c.prepareJobIsolation()
	if err == nil || !strings.Contains(err.Error(), "fs.protected_hardlinks=1") || !strings.Contains(err.Error(), `is "0"`) {
		t.Fatalf("err = %v, want a clear refusal naming protected_hardlinks", err)
	}
	// Nothing was created before the refusal.
	for _, p := range []string{c.JobHomeRoot, c.JobStateDir} {
		if _, err := os.Lstat(p); err == nil && p != "" && strings.HasPrefix(p, t.TempDir()) {
			t.Errorf("%s created before the check", p)
		}
	}
	// Without job_user the check is not asked for.
	c.JobUser = ""
	if iso, err := c.prepareJobIsolation(); iso != nil || err != nil {
		t.Fatalf("job_user unset: %v %v", iso, err)
	}
}

// --- audit fallback import before the sweep ------------------------------------

type sweepEnv struct {
	dirs  *claude.JobDirs
	store *job.Store
	imp   *fallbackImporter
	got   []audit.Record
	log   *bytes.Buffer
}

func fallbackLine(tool string) string {
	return fmt.Sprintf(`{"time":%q,"session_id":"s","tool":%q,"decision":"ask","rules":[],"reason":"r","job_id":"someone-else","unverified":false}`+"\n",
		time.Now().UTC().Format(time.RFC3339), tool)
}

func newSweepEnv(t *testing.T, withSink bool) *sweepEnv {
	t.Helper()
	base := t.TempDir()
	e := &sweepEnv{log: &bytes.Buffer{}}
	e.dirs = &claude.JobDirs{HomeRoot: filepath.Join(base, "home"), StateRoot: filepath.Join(base, "state"), UID: os.Getuid(), GID: os.Getgid()}
	for _, p := range []string{e.dirs.HomeRoot, e.dirs.StateRoot} {
		if err := os.Mkdir(p, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	st, err := job.Open(filepath.Join(base, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.store = st
	var sink func(audit.Record) error
	if withSink {
		sink = func(r audit.Record) error { e.got = append(e.got, r); return nil }
	}
	log := slog.New(slog.NewTextHandler(e.log, nil))
	e.imp, err = newFallbackImporter(e.dirs.StateRoot, filepath.Join(base, "imported"), sink, log)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *sweepEnv) addJob(t *testing.T, id string, state job.State, fallback string) {
	t.Helper()
	if err := e.store.Save(context.Background(), &job.Job{ID: id, State: state, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.addDirs(t, id, fallback)
}

func (e *sweepEnv) addDirs(t *testing.T, id, fallback string) {
	t.Helper()
	if _, _, err := e.dirs.Ensure(id); err != nil {
		t.Fatal(err)
	}
	if fallback != "" {
		p := filepath.Join(e.dirs.StateRoot, id, "audit", audit.FallbackFile)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fallback), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *sweepEnv) sweep() {
	sweepJobDirs(context.Background(), e.dirs, e.store, e.imp, slog.New(slog.NewTextHandler(e.log, nil)))
}

func (e *sweepEnv) exists(id string) bool {
	_, err := os.Lstat(filepath.Join(e.dirs.StateRoot, id))
	return err == nil
}

func TestSweepImportsFallbackBeforeRemovingTerminalJob(t *testing.T) {
	e := newSweepEnv(t, true)
	e.addJob(t, "done1", job.Done, fallbackLine("Bash")+fallbackLine("Write"))
	e.addJob(t, "live1", job.Running, fallbackLine("Read"))
	e.sweep()
	if e.exists("done1") {
		t.Fatal("the finished job's state dir must be removed")
	}
	if !e.exists("live1") {
		t.Fatal("a running job's state dir must stay")
	}
	if len(e.got) != 2 {
		t.Fatalf("imported %d records, want the 2 of the finished job", len(e.got))
	}
	for _, r := range e.got {
		if r.JobID != "done1" || !r.Unverified {
			t.Fatalf("record %+v must carry the daemon-set job id and be marked unverified", r)
		}
	}
	// The marker is gone with the directory; a second sweep imports nothing more.
	if ents, _ := os.ReadDir(e.imp.markers); len(ents) != 0 {
		t.Fatalf("markers left: %v", ents)
	}
	e.sweep()
	if len(e.got) != 2 {
		t.Fatalf("second sweep imported again: %d", len(e.got))
	}
}

func TestSweepNeverImportsTwiceAfterAFailedRemoval(t *testing.T) {
	e := newSweepEnv(t, true)
	e.addJob(t, "done1", job.Failed, fallbackLine("Bash"))
	// A removal that fails is retried by the next sweep, which calls the before
	// hook again: the marker made before the first import keeps it to one.
	e.imp.terminal["done1"] = true
	e.imp.before("done1")
	e.imp.before("done1") // retry after a failed removal
	e.imp.before("done1") // ... and again, or after a daemon restart
	if len(e.got) != 1 {
		t.Fatalf("imported %d times, want once", len(e.got))
	}
	if ents, _ := os.ReadDir(e.imp.markers); len(ents) != 1 {
		t.Fatalf("the marker must stay while the removal is pending: %v", ents)
	}
	// A fresh importer (daemon restart) sees the marker on disk too.
	again := &fallbackImporter{stateRoot: e.imp.stateRoot, markers: e.imp.markers, sink: e.imp.sink, log: e.imp.log, terminal: map[string]bool{"done1": true}}
	again.before("done1")
	if len(e.got) != 1 {
		t.Fatalf("imported again after a restart: %d", len(e.got))
	}
	e.sweep() // the real removal; its own before hook is a no-op for the same reason
	if e.exists("done1") || len(e.got) != 1 {
		t.Fatalf("after the sweep: exists %v, imported %d", e.exists("done1"), len(e.got))
	}
	if ents, _ := os.ReadDir(e.imp.markers); len(ents) != 0 {
		t.Fatalf("markers left: %v", ents)
	}
}

func TestSweepOfAnAlreadyGoneStateDirIsQuiet(t *testing.T) {
	e := newSweepEnv(t, true)
	e.addJob(t, "done1", job.Done, "")
	if err := os.RemoveAll(filepath.Join(e.dirs.StateRoot, "done1")); err != nil { // only the home is left
		t.Fatal(err)
	}
	e.sweep()
	if len(e.got) != 0 || strings.Contains(e.log.String(), "level=WARN") {
		t.Fatalf("imported %d, log:\n%s", len(e.got), e.log)
	}
}

func TestSweepDoesNotImportForUnknownJobsOrWithoutAudit(t *testing.T) {
	e := newSweepEnv(t, true)
	e.addDirs(t, "ghost", fallbackLine("Bash")) // dir without a job in the store
	e.sweep()
	if e.exists("ghost") || len(e.got) != 0 {
		t.Fatalf("unknown job: exists %v, imported %d (only finished jobs are imported)", e.exists("ghost"), len(e.got))
	}
	off := newSweepEnv(t, false) // audit log disabled
	off.addJob(t, "done1", job.Done, fallbackLine("Bash"))
	off.sweep()
	if off.exists("done1") {
		t.Fatal("the directory is still removed without an audit log")
	}
}

// --- insecure run copy alert ------------------------------------------------------

type fakeInsecure struct {
	n    uint64
	accs map[string]error
}

func (f *fakeInsecure) InsecureCount() uint64      { return f.n }
func (f *fakeInsecure) Insecure() map[string]error { return f.accs }

func TestInsecureWatcherAlertsOncePerChange(t *testing.T) {
	var buf bytes.Buffer
	src := &fakeInsecure{accs: map[string]error{}}
	w := &insecureWatcher{src: src, log: slog.New(slog.NewTextHandler(&buf, nil))}
	w.check()
	if buf.Len() != 0 {
		t.Fatalf("no alert while the count is 0: %s", buf.String())
	}
	src.n, src.accs = 1, map[string]error{"main": errors.New("secret path /x/y")}
	w.check()
	w.check() // unchanged: quiet
	if got := strings.Count(buf.String(), "level=ERROR"); got != 1 {
		t.Fatalf("%d alerts for one change:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "main") || strings.Contains(buf.String(), "/x/y") {
		t.Fatalf("the alert names the account and not the error text:\n%s", buf.String())
	}
	src.n, src.accs = 3, map[string]error{"main": nil, "b": nil}
	w.check()
	if got := strings.Count(buf.String(), "level=ERROR"); got != 2 || !strings.Contains(buf.String(), "new=2") {
		t.Fatalf("growth must alert again with the delta:\n%s", buf.String())
	}
	src.n = 0 // a reset (forget) re-arms without an alert
	w.check()
	src.n = 1
	w.check()
	if got := strings.Count(buf.String(), "level=ERROR"); got != 3 {
		t.Fatalf("after a reset the next growth alerts:\n%s", buf.String())
	}
}
