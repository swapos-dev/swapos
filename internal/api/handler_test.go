package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

type fakeBackend struct {
	jobs    map[string]*job.Job
	specs   map[string]job.RunSpec
	events  map[string][]job.Event
	err     error // returned by every operation when set
	calls   []string
	lastSub supervisor.Spec
	wds     map[string]job.Workdir // recorded working directories, overriding the derived ones
	nowd    map[string]bool        // jobs with no recorded working directory
}

func newFake() *fakeBackend {
	return &fakeBackend{jobs: map[string]*job.Job{}, specs: map[string]job.RunSpec{}, events: map[string][]job.Event{}}
}

func (f *fakeBackend) add(id, parent string, st job.State) *job.Job {
	j := &job.Job{ID: id, ParentID: parent, State: st, CreatedAt: time.Unix(1_800_000_000+int64(len(f.jobs)), 0).UTC()}
	f.jobs[id] = j
	return j
}

func (f *fakeBackend) SubmitWithSpec(_ context.Context, sp supervisor.Spec, rs job.RunSpec) (*job.Job, error) {
	if f.err != nil {
		return nil, f.err
	}
	if _, ok := f.jobs[sp.ID]; ok {
		return nil, fmt.Errorf("%w: %s", supervisor.ErrExists, sp.ID)
	}
	f.lastSub = sp
	j := f.add(sp.ID, sp.ParentID, job.Queued)
	f.specs[sp.ID] = rs
	return j, nil
}

func (f *fakeBackend) op(name, id, reason string, to job.State) error {
	f.calls = append(f.calls, name+":"+id+":"+reason)
	if f.err != nil {
		return f.err
	}
	j, ok := f.jobs[id]
	if !ok {
		return job.ErrNotFound
	}
	if !job.CanTransition(j.State, to) {
		return fmt.Errorf("%w: %s is %s", supervisor.ErrInvalidState, id, j.State)
	}
	j.State = to
	return nil
}

func (f *fakeBackend) Pause(_ context.Context, id, r string) error {
	return f.op("pause", id, r, job.Paused)
}
func (f *fakeBackend) Resume(_ context.Context, id string) error {
	return f.op("resume", id, "", job.Queued)
}
func (f *fakeBackend) Retry(_ context.Context, id string) error {
	return f.op("retry", id, "", job.Queued)
}
func (f *fakeBackend) Cancel(_ context.Context, id, r string) error {
	return f.op("cancel", id, r, job.Cancelled)
}

func (f *fakeBackend) Get(_ context.Context, id string) (*job.Job, error) {
	if f.err != nil {
		return nil, f.err
	}
	j, ok := f.jobs[id]
	if !ok {
		return nil, job.ErrNotFound
	}
	c := *j
	return &c, nil
}

func (f *fakeBackend) List(_ context.Context, states ...job.State) ([]*job.Job, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []*job.Job
	for i := 0; i < len(f.jobs); i++ { // stable order: by creation
		for _, j := range f.jobs {
			if !j.CreatedAt.Equal(time.Unix(1_800_000_000+int64(i), 0).UTC()) {
				continue
			}
			if len(states) == 0 {
				out = append(out, j)
				continue
			}
			for _, s := range states {
				if j.State == s {
					out = append(out, j)
				}
			}
		}
	}
	return out, nil
}

func (f *fakeBackend) Children(_ context.Context, parent string) ([]*job.Job, error) {
	var out []*job.Job
	for _, j := range f.jobs {
		if j.ParentID == parent {
			out = append(out, j)
		}
	}
	return out, nil
}

func (f *fakeBackend) Events(_ context.Context, id string) ([]job.Event, error) {
	return f.events[id], nil
}

type resp struct {
	code int
	body string
	hdr  http.Header
}

func call(h http.Handler, method, path, body string) resp {
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Body.String(), rec.Header()}
}

func (r resp) errMsg(t *testing.T) string {
	t.Helper()
	if ct := r.hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("error content type = %q, body %q", ct, r.body)
	}
	var e Error
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Error == "" {
		t.Fatalf("not an Error body: %q (%v)", r.body, err)
	}
	return e.Error
}

const okSubmit = `{"id":"a1","spec":{"dir":"/w","prompt":"hi"}}`

func TestHealth(t *testing.T) {
	h := NewHandler(newFake(), nil, "1.2.3")
	r := call(h, "GET", "/v1/health", "")
	var got Health
	json.Unmarshal([]byte(r.body), &got)
	if r.code != 200 || got.Version != "1.2.3" {
		t.Fatalf("%d %s", r.code, r.body)
	}
}

func TestSubmit(t *testing.T) {
	f := newFake()
	h := NewHandler(f, nil, "v")
	r := call(h, "POST", "/v1/jobs", `{"id":"a1","parent_id":"p","project":"x","expected_duration":"30m","max_runtime":"4h","spec":{"dir":"/w","prompt":"hi","allowed_tools":["Read"]}}`)
	if r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	var v JobView
	json.Unmarshal([]byte(r.body), &v)
	if v.ID != "a1" || v.State != "queued" || v.ParentID != "p" {
		t.Fatalf("view = %+v", v)
	}
	if f.lastSub.ExpectedDuration != 30*time.Minute || f.lastSub.MaxRuntime != 4*time.Hour {
		t.Fatalf("durations not parsed: %+v", f.lastSub)
	}
	if got := f.specs["a1"]; got.Dir != "/w" || len(got.AllowedTools) != 1 {
		t.Fatalf("spec = %+v", got)
	}

	// Generated id.
	r = call(h, "POST", "/v1/jobs", `{"spec":{"dir":"/w","prompt":"hi"}}`)
	json.Unmarshal([]byte(r.body), &v)
	if r.code != 201 || !idRe.MatchString(v.ID) {
		t.Fatalf("generated id: %d %s", r.code, r.body)
	}

	// Duplicate → 409.
	r = call(h, "POST", "/v1/jobs", okSubmit)
	if r.code != 409 {
		t.Fatalf("duplicate: %d %s", r.code, r.body)
	}
	r.errMsg(t)
}

func TestSubmitBadInput(t *testing.T) {
	h := NewHandler(newFake(), nil, "v")
	long := strings.Repeat("a", 65)
	cases := map[string]string{
		"bad id chars":     `{"id":"a b","spec":{"dir":"/w","prompt":"p"}}`,
		"path in id":       `{"id":"../x","spec":{"dir":"/w","prompt":"p"}}`,
		"long id":          `{"id":"` + long + `","spec":{"dir":"/w","prompt":"p"}}`,
		"bad parent":       `{"id":"a","parent_id":"a/b","spec":{"dir":"/w","prompt":"p"}}`,
		"no dir":           `{"id":"a","spec":{"prompt":"p"}}`,
		"relative dir":     `{"id":"a","spec":{"dir":"w","prompt":"p"}}`,
		"no prompt":        `{"id":"a","spec":{"dir":"/w"}}`,
		"bad duration":     `{"id":"a","max_runtime":"soon","spec":{"dir":"/w","prompt":"p"}}`,
		"negative":         `{"id":"a","stall_after":"-5m","spec":{"dir":"/w","prompt":"p"}}`,
		"unknown field":    `{"id":"a","bogus":1,"spec":{"dir":"/w","prompt":"p"}}`,
		"unknown spec key": `{"id":"a","spec":{"dir":"/w","prompt":"p","evil":true}}`,
		"not json":         `{`,
		"empty body":       ``,
		"trailing":         `{"id":"a","spec":{"dir":"/w","prompt":"p"}} {}`,
	}
	for name, body := range cases {
		r := call(h, "POST", "/v1/jobs", body)
		if r.code != 400 {
			t.Errorf("%s: code %d, body %s", name, r.code, r.body)
			continue
		}
		r.errMsg(t)
	}
}

func TestSubmitResumeNeedsNoPrompt(t *testing.T) {
	h := NewHandler(newFake(), nil, "v")
	r := call(h, "POST", "/v1/jobs", `{"id":"a","session":"s1","spec":{"dir":"/w"}}`)
	if r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
}

func TestBodyCap(t *testing.T) {
	h := NewHandler(newFake(), nil, "v")
	big := `{"id":"a","spec":{"dir":"/w","prompt":"` + strings.Repeat("x", 1<<20) + `"}}`
	r := call(h, "POST", "/v1/jobs", big)
	if r.code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code %d", r.code)
	}
	r.errMsg(t)
	r = call(h, "POST", "/v1/jobs/a/pause", `{"reason":"`+strings.Repeat("x", 1<<20)+`"}`)
	if r.code != http.StatusRequestEntityTooLarge {
		t.Fatalf("action body cap: %d", r.code)
	}
}

func TestListAndGet(t *testing.T) {
	f := newFake()
	f.add("a", "", job.Running)
	f.add("b", "", job.Done)
	f.add("c", "", job.Paused)
	h := NewHandler(f, nil, "v")

	ids := func(path string) string {
		r := call(h, "GET", path, "")
		if r.code != 200 {
			t.Fatalf("%s: %d %s", path, r.code, r.body)
		}
		var vs []JobView
		if err := json.Unmarshal([]byte(r.body), &vs); err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, v := range vs {
			s = append(s, v.ID)
		}
		return strings.Join(s, ",")
	}
	if got := ids("/v1/jobs"); got != "a,b,c" {
		t.Errorf("all = %s", got)
	}
	if got := ids("/v1/jobs?state=done&state=paused"); got != "b,c" {
		t.Errorf("filtered = %s", got)
	}
	f2 := NewHandler(newFake(), nil, "v")
	if r := call(f2, "GET", "/v1/jobs", ""); strings.TrimSpace(r.body) != "[]" {
		t.Errorf("empty list must be [], got %q", r.body)
	}
	if r := call(h, "GET", "/v1/jobs?state=bogus", ""); r.code != 400 {
		t.Errorf("bogus state: %d", r.code)
	}

	r := call(h, "GET", "/v1/jobs/a", "")
	var v JobView
	json.Unmarshal([]byte(r.body), &v)
	if r.code != 200 || v.ID != "a" || v.State != "running" {
		t.Fatalf("%d %s", r.code, r.body)
	}
	if r := call(h, "GET", "/v1/jobs/zzz", ""); r.code != 404 {
		t.Errorf("unknown job: %d", r.code)
	} else {
		r.errMsg(t)
	}
	if r := call(h, "GET", "/v1/jobs/bad%20id", ""); r.code != 400 {
		t.Errorf("bad id: %d", r.code)
	}
}

func TestEventsAndTree(t *testing.T) {
	f := newFake()
	f.add("root", "", job.Running)
	f.add("k1", "root", job.Running)
	f.add("k2", "root", job.Done)
	f.add("g1", "k1", job.Queued)
	f.events["root"] = []job.Event{{ID: 1, JobID: "root", At: time.Unix(5, 0).UTC(), Kind: job.EvState, Detail: "submitted"}}
	h := NewHandler(f, nil, "v")

	r := call(h, "GET", "/v1/jobs/root/events", "")
	var evs []EventView
	json.Unmarshal([]byte(r.body), &evs)
	if r.code != 200 || len(evs) != 1 || evs[0].Detail != "submitted" {
		t.Fatalf("%d %s", r.code, r.body)
	}
	if r := call(h, "GET", "/v1/jobs/none/events", ""); r.code != 404 {
		t.Errorf("events unknown: %d", r.code)
	}

	r = call(h, "GET", "/v1/jobs/root/tree", "")
	var tn TreeNode
	if err := json.Unmarshal([]byte(r.body), &tn); err != nil || r.code != 200 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	if tn.Job.ID != "root" || len(tn.Children) != 2 {
		t.Fatalf("tree = %+v", tn)
	}
	depth2 := 0
	for _, c := range tn.Children {
		depth2 += len(c.Children)
	}
	if depth2 != 1 {
		t.Fatalf("grandchildren = %d", depth2)
	}
	if r := call(h, "GET", "/v1/jobs/none/tree", ""); r.code != 404 {
		t.Errorf("tree unknown: %d", r.code)
	}
}

func TestTreeSurvivesParentCycle(t *testing.T) {
	f := newFake()
	f.add("a", "b", job.Running)
	f.add("b", "a", job.Running)
	h := NewHandler(f, nil, "v")
	r := call(h, "GET", "/v1/jobs/a/tree", "")
	if r.code != 200 {
		t.Fatalf("%d %s", r.code, r.body)
	}
}

func TestLogs(t *testing.T) {
	f := newFake()
	f.add("a", "", job.Running)
	var gotLines int
	logs := func(_ context.Context, id string, lines int) (string, error) {
		gotLines = lines
		if id == "nolog" {
			return "", job.ErrNotFound
		}
		return "line1\nline2\n", nil
	}
	h := NewHandler(f, logs, "v")

	r := call(h, "GET", "/v1/jobs/a/logs", "")
	if r.code != 200 || r.body != "line1\nline2\n" || gotLines != 200 {
		t.Fatalf("%d %q lines=%d", r.code, r.body, gotLines)
	}
	call(h, "GET", "/v1/jobs/a/logs?lines=50", "")
	if gotLines != 50 {
		t.Errorf("lines = %d", gotLines)
	}
	call(h, "GET", "/v1/jobs/a/logs?lines=99999", "")
	if gotLines != 5000 {
		t.Errorf("lines must be capped at 5000, got %d", gotLines)
	}
	for _, q := range []string{"0", "-3", "x", "1.5"} {
		if r := call(h, "GET", "/v1/jobs/a/logs?lines="+q, ""); r.code != 400 {
			t.Errorf("lines=%s: %d", q, r.code)
		}
	}
	if r := call(h, "GET", "/v1/jobs/zzz/logs", ""); r.code != 404 {
		t.Errorf("unknown job: %d", r.code)
	}
	if r := call(NewHandler(f, nil, "v"), "GET", "/v1/jobs/a/logs", ""); r.code != 501 {
		t.Errorf("no logs func: %d", r.code)
	}
	failing := NewHandler(f, func(context.Context, string, int) (string, error) { return "", errors.New("disk") }, "v")
	if r := call(failing, "GET", "/v1/jobs/a/logs", ""); r.code != 500 {
		t.Errorf("logs error: %d", r.code)
	}
}

func TestActions(t *testing.T) {
	f := newFake()
	f.add("run", "", job.Running)
	f.add("held", "", job.Paused)
	f.add("dead", "", job.Failed)
	h := NewHandler(f, nil, "v")

	type step struct {
		path, body string
		code       int
		state      string
	}
	for _, s := range []step{
		{"/v1/jobs/run/pause", `{"reason":"lunch"}`, 200, "paused"},
		{"/v1/jobs/run/pause", ``, 409, ""}, // already paused
		{"/v1/jobs/run/resume", ``, 200, "queued"},
		{"/v1/jobs/run/kill", `{"reason":"enough"}`, 200, "cancelled"},
		{"/v1/jobs/run/kill", ``, 409, ""}, // already cancelled
		{"/v1/jobs/run/retry", ``, 200, "queued"},
		{"/v1/jobs/held/resume", `{}`, 200, "queued"},
		{"/v1/jobs/dead/retry", ``, 200, "queued"},
		{"/v1/jobs/dead/resume", ``, 409, ""}, // queued cannot resume
		{"/v1/jobs/nope/pause", ``, 404, ""},
		{"/v1/jobs/nope/kill", ``, 404, ""},
		{"/v1/jobs/run/pause", `{"reason":"x","extra":1}`, 400, ""},
		{"/v1/jobs/bad%20id/pause", ``, 400, ""},
	} {
		r := call(h, "POST", s.path, s.body)
		if r.code != s.code {
			t.Errorf("%s %s: code %d, want %d (%s)", s.path, s.body, r.code, s.code, r.body)
			continue
		}
		if s.code == 200 {
			var v JobView
			json.Unmarshal([]byte(r.body), &v)
			if v.State != s.state {
				t.Errorf("%s: state %s, want %s", s.path, v.State, s.state)
			}
		} else {
			r.errMsg(t)
		}
	}
	joined := strings.Join(f.calls, " ")
	if !strings.Contains(joined, "pause:run:lunch") || !strings.Contains(joined, "cancel:run:enough") {
		t.Errorf("reasons not passed on: %s", joined)
	}
	if !strings.Contains(joined, "cancel:nope:killed by user") {
		t.Errorf("default kill reason missing: %s", joined)
	}
}

func TestBackendErrorIs500(t *testing.T) {
	f := newFake()
	f.err = errors.New("db on fire")
	h := NewHandler(f, nil, "v")
	for _, c := range [][2]string{{"GET", "/v1/jobs"}, {"GET", "/v1/jobs/a"}, {"POST", "/v1/jobs/a/pause"}} {
		r := call(h, c[0], c[1], "")
		if r.code != 500 {
			t.Errorf("%v: %d", c, r.code)
			continue
		}
		r.errMsg(t)
	}
	if r := call(h, "POST", "/v1/jobs", okSubmit); r.code != 500 {
		t.Errorf("submit: %d", r.code)
	}
}

func TestUnknownRouteAndMethod(t *testing.T) {
	h := NewHandler(newFake(), nil, "v")
	r := call(h, "GET", "/v2/jobs", "")
	if r.code != 404 {
		t.Fatalf("%d", r.code)
	}
	r.errMsg(t)
	r = call(h, "DELETE", "/v1/jobs/a", "")
	if r.code != 405 || r.hdr.Get("Allow") == "" {
		t.Fatalf("%d allow=%q", r.code, r.hdr.Get("Allow"))
	}
	r.errMsg(t)
}
