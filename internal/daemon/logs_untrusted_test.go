//go:build unix

package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

const logsSecret = "SECRET-outside-the-job"

// logsRig is the logs route source over a session store a "job" can write.
type logsRig struct {
	store      *job.Store
	rt         *claude.Runtime
	logs       api.LogsFunc
	transcript string // <session store>/<slug>/sess.jsonl
	outside    string // a directory outside the session store holding a secret
}

func newLogsRig(t *testing.T) *logsRig {
	t.Helper()
	s := newStore(t)
	sessions, outside := t.TempDir(), t.TempDir()
	rt := claude.NewRuntime(claude.RuntimeConfig{Store: sessions,
		Specs: func(string) (claude.RunSpec, error) { return claude.RunSpec{Dir: "/w"}, nil }})
	for _, j := range []*job.Job{
		{ID: "parent", Session: "sess", State: job.Running, CreatedAt: time.Now()},
		{ID: "child", ParentID: "parent", Session: "sess", State: job.Running, CreatedAt: time.Now()},
	} {
		if err := s.SaveWithSpec(context.Background(), j, job.RunSpec{Dir: "/w", Prompt: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	r := &logsRig{store: s, rt: rt, logs: transcriptTail(rt, s), outside: outside,
		transcript: filepath.Join(sessions, claude.Slug("/w"), "sess.jsonl")}
	if err := os.MkdirAll(filepath.Dir(r.transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLog(t, filepath.Join(outside, "sess.jsonl"), logsSecret+"\n")
	return r
}

func writeLog(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tail calls the logs source and fails the test if it does not return promptly.
func (r *logsRig) tail(t *testing.T, lines int) (string, error) {
	t.Helper()
	type res struct {
		s   string
		err error
	}
	done := make(chan res, 1)
	go func() {
		s, err := r.logs(context.Background(), "parent", lines)
		done <- res{s, err}
	}()
	select {
	case v := <-done:
		return v.s, v.err
	case <-time.After(5 * time.Second):
		t.Fatal("the logs source blocked")
		return "", nil
	}
}

func (r *logsRig) refused(t *testing.T) {
	t.Helper()
	got, err := r.tail(t, 100)
	if err == nil || got != "" {
		t.Fatalf("logs = %q, err = %v; want a refusal", got, err)
	}
}

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func TestLogsNormalAndMissing(t *testing.T) {
	r := newLogsRig(t)
	if got, err := r.tail(t, 10); got != "" || err != nil {
		t.Fatalf("no transcript yet: %q, %v", got, err)
	}
	if err := os.Remove(filepath.Dir(r.transcript)); err != nil {
		t.Fatal(err)
	}
	if got, err := r.tail(t, 10); got != "" || err != nil {
		t.Fatalf("no project directory yet: %q, %v", got, err)
	}
	if err := os.Mkdir(filepath.Dir(r.transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLog(t, r.transcript, "a\nb\nc\n")
	if got, err := r.tail(t, 2); got != "b\nc\n" || err != nil {
		t.Fatalf("tail = %q, %v", got, err)
	}
}

func TestLogsRefuseSymlinkedTranscript(t *testing.T) {
	r := newLogsRig(t)
	symlink(t, filepath.Join(r.outside, "sess.jsonl"), r.transcript)
	r.refused(t)
}

// A relative link that stays inside its directory is not followed either.
func TestLogsRefuseSymlinkToSibling(t *testing.T) {
	r := newLogsRig(t)
	writeLog(t, filepath.Join(filepath.Dir(r.transcript), "other.jsonl"), logsSecret+"\n")
	symlink(t, "other.jsonl", r.transcript)
	r.refused(t)
}

func TestLogsRefuseSymlinkedParent(t *testing.T) {
	r := newLogsRig(t)
	dir := filepath.Dir(r.transcript)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	symlink(t, r.outside, dir)
	r.refused(t)
	// and a relative link to another project directory inside the store
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(dir), "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLog(t, filepath.Join(other, "sess.jsonl"), logsSecret+"\n")
	symlink(t, "other", dir)
	r.refused(t)
}

func TestLogsRefuseFIFO(t *testing.T) {
	r := newLogsRig(t)
	if err := syscall.Mkfifo(r.transcript, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	r.refused(t)
}

func TestLogsRefuseFIFOAsParent(t *testing.T) {
	r := newLogsRig(t)
	dir := filepath.Dir(r.transcript)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(dir, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	// unblock a stuck open when the test ends
	t.Cleanup(func() {
		if f, err := os.OpenFile(dir, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
	r.refused(t)
}

func TestLogsRefuseDirectory(t *testing.T) {
	r := newLogsRig(t)
	if err := os.Mkdir(r.transcript, 0o700); err != nil {
		t.Fatal(err)
	}
	r.refused(t)
}

func TestLogsOversizeIsCapped(t *testing.T) {
	r := newLogsRig(t)
	line := strings.Repeat("x", 1023) + "\n"
	writeLog(t, r.transcript, "HEAD\n"+strings.Repeat(line, 2*maxLogTail/len(line))+"LAST\n")
	got, err := r.tail(t, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > maxLogTail || strings.Contains(got, "HEAD") || !strings.HasSuffix(got, "x\nLAST\n") || !strings.HasPrefix(got, "x") {
		t.Fatalf("%d bytes, starts %.20q", len(got), got)
	}
	if got, err := r.tail(t, 1); got != "LAST\n" || err != nil {
		t.Fatalf("one line = %.40q, %v", got, err)
	}
}

// The job socket has no logs route, for the caller's own job or a child, so a
// job cannot make the daemon read through a link it planted. The admin socket,
// which has one, refuses the link.
func TestLogsOverJobAndAdminSockets(t *testing.T) {
	r := newLogsRig(t)
	symlink(t, filepath.Join(r.outside, "sess.jsonl"), r.transcript)
	backend := api.Combine(nil, r.store)
	jobH := api.NewJobHandler(backend, "v", api.JobSocketConfig{Cgroups: true})
	get := func(h http.Handler, who, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if who != "" {
			req = req.WithContext(api.WithCaller(req.Context(), api.Caller{Job: who}))
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// the caller is identified: its own job is readable
	if rec := get(jobH, "parent", "/v1/jobs/child"); rec.Code != http.StatusOK {
		t.Fatalf("own child: %d %s", rec.Code, rec.Body)
	}
	for _, id := range []string{"parent", "child"} {
		rec := get(jobH, "parent", "/v1/jobs/"+id+"/logs")
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), logsSecret) {
			t.Errorf("job socket logs of %s: %d %s", id, rec.Code, rec.Body)
		}
		admin := api.NewHandler(backend, r.logs, "v")
		rec = get(admin, "", "/v1/jobs/"+id+"/logs")
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), logsSecret) {
			t.Errorf("admin logs of %s through a symlink: %d %s", id, rec.Code, rec.Body)
		}
	}
}
