package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/notify"
)

// The running daemon wakes a done parent once its child finished, resumes its
// session with the notifier's prompt and lists the root job's notifications.
func TestDaemonWakesDoneParent(t *testing.T) {
	r := startWith(t, 0, func(c *Config, work string) {
		c.Account = Account{Name: "acct", ConfigDir: filepath.Join(work, "claude-config")}
		c.Notify.WakeDebounce = 200 * time.Millisecond
	})
	r.submit(t, "par")
	first := r.waitState(t, "par", "done")
	_, err := r.client.Submit(context.Background(), api.SubmitRequest{ID: "kid", ParentID: "par",
		Spec: job.RunSpec{Dir: t.TempDir(), Prompt: "-hello"}})
	if err != nil {
		t.Fatal(err)
	}
	r.waitState(t, "kid", "done")
	deadline := time.Now().Add(10 * time.Second)
	for {
		args, _ := os.ReadFile(r.argsF)
		if strings.Contains(string(args), "SwapOS resumed job par") {
			for _, want := range []string{"--resume", first.Session, "kid: running → done"} {
				if !strings.Contains(string(args), want) {
					t.Errorf("resume lacks %q:\n%s", want, args)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("parent never woken\n%s", r.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.waitState(t, "par", "done")
	ns, err := r.client.Notifications(context.Background(), -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ns) != 2 {
		t.Fatalf("root notifications (par done twice, none for the child): %+v", ns)
	}
	for _, n := range ns {
		if n.JobID != "par" {
			t.Errorf("not a root job: %+v", n)
		}
	}
}

type recordResumer struct {
	st    *job.Store
	woken []string
}

func (r *recordResumer) Wake(ctx context.Context, id string, e job.Event) error {
	r.woken = append(r.woken, id)
	return r.st.AddEvents(ctx, e)
}

// A done job with per-job directories is woken only once the sweep removed them,
// after importing the audit fallback; so the removal cannot hit the woken run.
func TestWakeWaitsForTheJobDirSweep(t *testing.T) {
	ctx := context.Background()
	e := newSweepEnv(t, true)
	e.addJob(t, "par", job.Done, fallbackLine("Bash"))
	j, err := e.store.Get(ctx, "par")
	if err != nil {
		t.Fatal(err)
	}
	j.Session = "s"
	if err := e.store.Save(ctx, j, job.Event{JobID: "par", At: time.Now().Add(-time.Hour), Kind: job.EvChild,
		Detail: "kid: running → done: ok"}); err != nil {
		t.Fatal(err)
	}
	cfg := Defaults()
	cfg.Notify.WakeDebounce = 0
	w := notify.NewWaker(wakerConfig(&cfg, &jobIsolation{Dirs: e.dirs}, e.store, slog.New(slog.DiscardHandler)))
	r := &recordResumer{st: e.store}
	tick := func() {
		t.Helper()
		if err := w.Tick(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	// Only one of the two directories left is still not enough.
	if err := os.RemoveAll(filepath.Join(e.dirs.HomeRoot, "par")); err != nil {
		t.Fatal(err)
	}
	tick()
	if len(r.woken) != 0 {
		t.Fatalf("woken while the last run's directories exist: %v", r.woken)
	}
	e.sweep()
	if e.exists("par") || len(e.got) != 1 {
		t.Fatalf("sweep: exists %v, %d records imported", e.exists("par"), len(e.got))
	}
	tick()
	if len(r.woken) != 1 {
		t.Fatalf("not woken after the sweep: %v", r.woken)
	}
	if ents, _ := os.ReadDir(e.imp.markers); len(ents) != 0 {
		t.Fatalf("a marker is left that would hide the next run's records: %v", ents)
	}
}

func TestNotifyConfig(t *testing.T) {
	load := func(yaml string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("state_dir: /tmp/s\nsocket: /tmp/s/a.sock\n"+yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p, true)
	}
	c, err := load("")
	if err != nil || c.Notify.WakeDebounce != 2*time.Minute || c.Notify.MaxWakes != 10 || !c.Hooks.Notify {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = load("notify:\n  max_wakes: 0\n")
	if err != nil || c.Notify.MaxWakes != 0 || c.Notify.WakeDebounce != 2*time.Minute {
		t.Fatalf("partial block: %+v %v", c, err)
	}
	for _, bad := range []string{"notify:\n  wake_debounce: -1s\n", "notify:\n  max_wakes: -1\n",
		"notify:\n  max_wakes: 101\n", "notify:\n  nope: 1\n"} {
		if _, err := load(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestNotifyHookSettings(t *testing.T) {
	c := Defaults()
	c.SwaposBinary = "/usr/bin/swapos"
	const ups = `"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/usr/bin/swapos hook userpromptsubmit"}]}]`
	s, err := c.Settings()
	if err != nil || !strings.Contains(s, ups) {
		t.Fatalf("settings: %s %v", s, err)
	}
	c.Hooks.Notify = false
	if s, err = c.Settings(); err != nil || strings.Contains(s, "UserPromptSubmit") {
		t.Fatalf("notify off: %s %v", s, err)
	}
}
