//go:build unix

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/hook"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type hookEnv struct {
	t     *testing.T
	st    *job.Store
	state string
}

// newHookEnv serves the real job-socket handler for the caller job "parent".
func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "swn") // short: unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, id := range []string{"parent", "second"} {
		if err := st.Save(context.Background(), &job.Job{ID: id, State: job.Running}); err != nil {
			t.Fatal(err)
		}
	}
	sup := supervisor.New(supervisor.DefaultConfig(), st, clock.Real{}, nil, nil, nil)
	h := api.NewJobHandler(api.Combine(sup, st), "t", api.JobSocketConfig{Cgroups: true})
	sock := filepath.Join(dir, "j.sock")
	l, err := api.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(api.WithCaller(r.Context(), api.Caller{Job: "parent"})))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	e := &hookEnv{t: t, st: st, state: filepath.Join(dir, "state")}
	t.Setenv("SWAPOS_SOCKET", sock)
	t.Setenv("SWAPOS_JOB_ID", "parent")
	t.Setenv("SWAPOS_STATE_DIR", e.state)
	return e
}

func (e *hookEnv) add(jobID, kind string, details ...string) {
	e.t.Helper()
	for _, d := range details {
		if err := e.st.AddEvents(context.Background(), job.Event{JobID: jobID, At: time.Unix(1_800_000_000, 0), Kind: kind, Detail: d}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *hookEnv) run() string {
	e.t.Helper()
	out, err := Handle(context.Background(), &hook.Input{})
	if err != nil {
		e.t.Fatalf("the notifier must never fail: %v", err)
	}
	if out == nil {
		return ""
	}
	return out.AdditionalContext
}

func (e *hookEnv) cursorPath() string { return filepath.Join(e.state, "notify", "parent.cursor") }

func TestHookDeliversOnce(t *testing.T) {
	e := newHookEnv(t)
	if got := e.run(); got != "" {
		t.Fatalf("no events: %q", got)
	}
	e.add("parent", job.EvState, "queued → running: started")
	e.add("parent", job.EvChildSelf, "mine: running → cancelled: killed by job parent")
	e.add("second", job.EvChild, "foreign: running → done: ok")
	if got := e.run(); got != "" {
		t.Fatalf("only own child events: %q", got)
	}
	e.add("parent", job.EvChild, "kid: running → done: ok")
	got := e.run()
	if !strings.Contains(got, `"kid: running → done: ok"`) || strings.Contains(got, "foreign") || strings.Contains(got, "mine") {
		t.Fatalf("context: %q", got)
	}
	if got := e.run(); got != "" {
		t.Fatalf("delivered twice: %q", got)
	}
	e.add("parent", job.EvChild, "kid2: running → failed: boom")
	if got := e.run(); !strings.Contains(got, "kid2") || strings.Contains(got, `"kid:`) {
		t.Fatalf("only the new one: %q", got)
	}
}

func TestHookDeliversEverythingInOrderAcrossCalls(t *testing.T) {
	e := newHookEnv(t)
	for i := range 130 {
		e.add("parent", job.EvChild, fmt.Sprintf("kid%03d: running → done: %s", i, strings.Repeat("z", 100)))
	}
	seen, calls := 0, 0
	for ; calls < 50; calls++ {
		got := e.run()
		if got == "" {
			break
		}
		if len(got) > MaxBlockBytes {
			t.Fatalf("block of %d bytes", len(got))
		}
		if calls == 0 && !strings.Contains(got, "more events are pending") {
			t.Fatalf("pending not said: %s", got)
		}
		for strings.Contains(got, fmt.Sprintf("kid%03d:", seen)) {
			seen++
		}
	}
	if seen != 130 || calls < 2 {
		t.Fatalf("saw %d events in %d calls", seen, calls)
	}
}

func TestHookSkipsWhatAWakeCovered(t *testing.T) {
	e := newHookEnv(t)
	e.add("parent", job.EvChild, "earlier: running → done: ok")     // id 1
	e.add("parent", job.EvWake, "upto=1 from=0 wake=1/10 shown=1")  // id 2
	e.add("parent", job.EvChild, "omitted: running → failed: boom") // id 3
	e.add("parent", job.EvChild, "covered: running → done: ok")     // id 4
	e.add("parent", job.EvWake, "upto=4 from=1 wake=2/10 shown=4")  // id 5
	e.add("parent", job.EvChild, "fresh: running → done: ok")       // id 6
	got := e.run()
	if strings.Contains(got, "earlier") || strings.Contains(got, "covered") ||
		!strings.Contains(got, "omitted") || !strings.Contains(got, "fresh") {
		t.Fatalf("context: %q", got)
	}
	if got := e.run(); got != "" {
		t.Fatalf("delivered twice: %q", got)
	}
}

// The events a wake prompt left out are delivered, also past a page of shown ones.
func TestHookReadsPastAPageOfShownEvents(t *testing.T) {
	e := newHookEnv(t)
	var shown []int64
	for i := range 110 {
		e.add("parent", job.EvChild, fmt.Sprintf("seen%d: running → done: ok", i))
		shown = append(shown, int64(i+1))
	}
	e.add("parent", job.EvChild, "left-out: running → failed: boom") // id 111
	e.add("parent", job.EvWake, "upto=111 from=0 wake=1/10 shown="+joinIDs(shown))
	got := e.run()
	if strings.Contains(got, "seen") || !strings.Contains(got, "left-out") {
		t.Fatalf("context: %q", got)
	}
	if got := e.run(); got != "" {
		t.Fatalf("delivered twice: %q", got)
	}
}

func TestHookDoesNothingOutsideAJob(t *testing.T) {
	e := newHookEnv(t)
	e.add("parent", job.EvChild, "kid: running → done: ok")
	for _, c := range []struct{ env, val string }{
		{"SWAPOS_SOCKET", ""}, {"SWAPOS_JOB_ID", ""}, {"SWAPOS_JOB_ID", "../x"}, {"SWAPOS_STATE_DIR", ""},
		{"SWAPOS_SOCKET", "/nonexistent.sock"},
		{"SWAPOS_JOB_ID", "second"}, // another job: the socket answers 404
	} {
		old := os.Getenv(c.env)
		t.Setenv(c.env, c.val)
		if got := e.run(); got != "" {
			t.Errorf("%s=%q: %q", c.env, c.val, got)
		}
		t.Setenv(c.env, old)
	}
	if out, err := Handle(context.Background(), &hook.Input{AgentID: "sub"}); out != nil || err != nil {
		t.Errorf("sub-agent hook: %v %v", out, err)
	}
	if got := e.run(); got == "" {
		t.Error("nothing above may have consumed the notice")
	}
}

func TestHookThroughRunEncodesBothEvents(t *testing.T) {
	e := newHookEnv(t)
	Register()
	for event, name := range map[string]string{hook.EventUserPromptSubmit: "UserPromptSubmit", hook.EventPostToolUse: "PostToolUse"} {
		var w bytes.Buffer
		if err := hook.Run(context.Background(), event, strings.NewReader(`{"session_id":"s"}`), &w); err != nil || strings.TrimSpace(w.String()) != "{}" {
			t.Fatalf("%s without events: %q %v", event, w.String(), err)
		}
		e.add("parent", job.EvChild, name+": running → done: ok")
		w.Reset()
		if err := hook.Run(context.Background(), event, strings.NewReader(`{"session_id":"s"}`), &w); err != nil {
			t.Fatal(err)
		}
		var got struct {
			H struct {
				Name string `json:"hookEventName"`
				Ctx  string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(w.Bytes(), &got); err != nil || got.H.Name != name || !strings.Contains(got.H.Ctx, name+": running") {
			t.Fatalf("%s: %s (%v)", event, w.String(), err)
		}
	}
}

func TestCursorUnwritableGivesNoContext(t *testing.T) {
	e := newHookEnv(t)
	e.add("parent", job.EvChild, "kid: running → done: ok")
	if err := os.MkdirAll(e.cursorPath(), 0o700); err != nil { // a directory where the file goes
		t.Fatal(err)
	}
	if got := e.run(); got != "" {
		t.Fatalf("context without a saved cursor: %q", got)
	}
}

func TestReadCursorUntrusted(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c")
	if readCursor(p) != 0 {
		t.Error("missing file")
	}
	for content, want := range map[string]int64{
		"42\n": 42, "": 0, "garbage": 0, "-5": 0, "1e3": 0, "99999999999999999999": 0,
		"7" + strings.Repeat(" ", 100): 0, strings.Repeat("1", 1<<20): 0,
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readCursor(p); got != want {
			t.Errorf("%.20q: %d, want %d", content, got, want)
		}
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("9"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := readCursor(link); got != 0 {
		t.Errorf("symlink followed: %d", got)
	}
	// Writing replaces the link and leaves its target alone.
	if err := writeCursor(link, 11); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "9" {
		t.Errorf("target changed: %q", b)
	}
	if got := readCursor(link); got != 11 {
		t.Errorf("after write: %d", got)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readCursor(fifo); got != 0 { // must also not block
		t.Errorf("fifo: %d", got)
	}
}

func TestCursorLockSymlinkRefused(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c")
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), p+".lock"); err != nil {
		t.Fatal(err)
	}
	if _, ok := lockCursor(p); ok {
		t.Fatal("lock through a symlink")
	}
	q := filepath.Join(dir, "d")
	unlock, ok := lockCursor(q)
	if !ok {
		t.Fatal("lock")
	}
	if _, again := lockCursor(q); again {
		t.Fatal("second holder")
	}
	unlock()
	if unlock, ok = lockCursor(q); !ok {
		t.Fatal("lock after unlock")
	}
	unlock()
}
