package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
)

// fakeAPI is a daemon on a temp unix socket. It records every request and
// answers with the handler of the test.
type fakeAPI struct {
	mu   sync.Mutex
	reqs []string // "METHOD /path?query body"
	h    http.HandlerFunc
}

func (f *fakeAPI) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func startAPI(t testing.TB, h http.HandlerFunc) (*fakeAPI, *api.Client) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mcp") // unix socket paths must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAPI{h: h}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		f.mu.Unlock()
		f.h(w, r)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	c := api.NewClient(sock)
	t.Cleanup(c.Close)
	return f, c
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jobIn(state string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		answer(w, 200, api.JobView{ID: "j1", State: state})
	}
}

// peer is the client side of a running Serve.
type peer struct {
	t     *testing.T
	in    *io.PipeWriter
	lines chan string
	done  chan error
}

func serve(t *testing.T, c *api.Client, mut ...func(*Server)) *peer {
	t.Helper()
	s := New(c, "test")
	s.pollMin, s.pollMax = time.Millisecond, 5*time.Millisecond
	for _, m := range mut {
		m(s)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &peer{t: t, in: inW, lines: make(chan string, 64), done: make(chan error, 1)}
	go func() {
		p.done <- s.Serve(context.Background(), inR, outW)
		outW.Close()
	}()
	go func() {
		defer close(p.lines)
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 16<<20)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
	}()
	t.Cleanup(p.close)
	return p
}

// close ends stdin and waits for Serve to return.
func (p *peer) close() {
	p.in.Close()
	select {
	case err, ok := <-p.done:
		if ok {
			close(p.done)
			if err != nil {
				p.t.Errorf("Serve: %v", err)
			}
		}
	case <-time.After(5 * time.Second):
		p.t.Error("Serve did not return after stdin closed")
	}
}

func (p *peer) send(line string) {
	p.t.Helper()
	if _, err := io.WriteString(p.in, line+"\n"); err != nil {
		p.t.Fatal(err)
	}
}

type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  map[string]any  `json:"result"`
	Error   *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func (p *peer) recv() reply {
	p.t.Helper()
	select {
	case line, ok := <-p.lines:
		if !ok {
			p.t.Fatal("output closed")
		}
		var r reply
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.JSONRPC != "2.0" {
			p.t.Fatalf("bad answer %q: %v", line, err)
		}
		return r
	case <-time.After(5 * time.Second):
		p.t.Fatal("no answer")
	}
	return reply{}
}

func (p *peer) do(line string) reply {
	p.t.Helper()
	p.send(line)
	return p.recv()
}

const initLine = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func (p *peer) init() {
	p.t.Helper()
	if r := p.do(initLine); r.Error != nil {
		p.t.Fatalf("initialize: %+v", r.Error)
	}
	p.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

func callLine(id int, tool, args string) string {
	b, _ := json.Marshal(id)
	return `{"jsonrpc":"2.0","id":` + string(b) + `,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
}

// call runs a tool and returns its decoded text content.
func (p *peer) call(tool, args string) (map[string]any, bool) {
	p.t.Helper()
	return toolText(p.t, p.do(callLine(1, tool, args)))
}

func toolText(t *testing.T, r reply) (map[string]any, bool) {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("protocol error: %+v", r.Error)
	}
	content, ok := r.Result["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("result %v", r.Result)
	}
	c := content[0].(map[string]any)
	if c["type"] != "text" {
		t.Fatalf("content %v", c)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(c["text"].(string)), &m); err != nil {
		t.Fatalf("text is not JSON: %v", c["text"])
	}
	isErr, _ := r.Result["isError"].(bool)
	return m, isErr
}

func TestInitializeNegotiatesTheVersion(t *testing.T) {
	_, c := startAPI(t, jobIn("done"))
	for offered, want := range map[string]string{
		"2025-11-25": "2025-11-25", "2025-06-18": "2025-06-18",
		// Unknown versions and those with batching get the latest handshake one.
		"2025-03-26": "2025-11-25", "2024-11-05": "2025-11-25", "2026-07-28": "2025-11-25", "1.0": "2025-11-25",
	} {
		p := serve(t, c)
		r := p.do(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + offered + `","capabilities":{}}}`)
		if r.Error != nil || r.Result["protocolVersion"] != want || string(r.ID) != "1" {
			t.Errorf("%s: %+v %+v, want %s", offered, r.Result, r.Error, want)
		}
		caps, _ := r.Result["capabilities"].(map[string]any)
		if _, ok := caps["tools"]; !ok || len(caps) != 1 {
			t.Errorf("capabilities %v", caps)
		}
		if info, _ := r.Result["serverInfo"].(map[string]any); info["name"] != "swapos" || info["version"] != "test" {
			t.Errorf("serverInfo %v", info)
		}
		if _, ok := r.Result["resultType"]; ok {
			t.Error("resultType belongs to the stateless revision only")
		}
		p.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		if r := p.do(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); r.Error != nil || string(r.ID) != "2" {
			t.Errorf("ping: %+v", r)
		}
	}
	p := serve(t, c)
	if r := p.do(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`); r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Errorf("initialize without a version: %+v", r)
	}
	if r := p.do(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); r.Error == nil || r.Error.Code != codeInvalidRequest {
		t.Errorf("tools/list before initialize: %+v", r)
	}
}

func TestStatelessRequests(t *testing.T) {
	f, c := startAPI(t, jobIn("done"))
	p := serve(t, c)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	check := func(r reply) {
		t.Helper()
		m, _ := r.Result["_meta"].(map[string]any)
		if r.Error != nil || r.Result["resultType"] != "complete" || m["io.modelcontextprotocol/serverInfo"] == nil {
			t.Fatalf("%+v %+v", r.Result, r.Error)
		}
	}
	r := p.do(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + meta + `}}`)
	check(r)
	if !reflect.DeepEqual(r.Result["supportedVersions"], []any{"2026-07-28"}) || r.Result["cacheScope"] != "private" || r.Result["ttlMs"] == nil {
		t.Errorf("discover %v", r.Result)
	}
	r = p.do(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{` + meta + `}}`)
	check(r)
	if tools, _ := r.Result["tools"].([]any); len(tools) != 4 || r.Result["ttlMs"] == nil || r.Result["cacheScope"] == nil {
		t.Errorf("tools/list %v", r.Result)
	}
	r = p.do(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{` + meta + `,"name":"job_status","arguments":{"id":"j1"}}}`)
	check(r)
	if m, isErr := toolText(t, r); isErr || m["state"] != "done" || len(f.requests()) != 1 {
		t.Errorf("tools/call %v %v", m, f.requests())
	}
	// The handshake-only method does not exist here.
	if r := p.do(`{"jsonrpc":"2.0","id":4,"method":"ping","params":{` + meta + `}}`); r.Error == nil || r.Error.Code != codeMethodNotFound {
		t.Errorf("ping: %+v", r)
	}
	r = p.do(`{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01"}}}`)
	if r.Error == nil || r.Error.Code != codeUnsupportedVersion || r.Error.Data["requested"] != "1900-01-01" ||
		!reflect.DeepEqual(r.Error.Data["supported"], []any{"2026-07-28"}) {
		t.Errorf("unsupported version: %+v", r.Error)
	}
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":6,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":7}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"server/discover"}`,
	} {
		if r := p.do(line); r.Error == nil || r.Error.Code != codeInvalidParams {
			t.Errorf("%s: %+v", line, r)
		}
	}
}

func TestToolsListSchema(t *testing.T) {
	_, c := startAPI(t, jobIn("done"))
	p := serve(t, c)
	p.init()
	r := p.do(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	tools, _ := r.Result["tools"].([]any)
	want := map[string]struct{ props, required string }{
		"job_submit": {"expected_duration extra_env max_runtime prompt workdir", "prompt workdir"},
		"job_status": {"id", "id"},
		"job_wait":   {"id timeout_seconds", "id"},
		"job_events": {"after id kind", "id"},
	}
	if len(tools) != len(want) || len(toolFuncs) != len(want) {
		t.Fatalf("tools %v", tools)
	}
	for _, raw := range tools {
		tl := raw.(map[string]any)
		name := tl["name"].(string)
		s := tl["inputSchema"].(map[string]any)
		if s["type"] != "object" || s["additionalProperties"] != false || tl["description"] == "" || toolFuncs[name] == nil {
			t.Errorf("%s: %v", name, tl)
		}
		var props []string
		for k := range s["properties"].(map[string]any) {
			props = append(props, k)
		}
		var req []string
		for _, k := range s["required"].([]any) {
			req = append(req, k.(string))
		}
		slices.Sort(props)
		if got := strings.Join(props, " "); got != want[name].props || strings.Join(req, " ") != want[name].required {
			t.Errorf("%s: properties %q required %q", name, got, req)
		}
	}
	wait := tools[2].(map[string]any)["inputSchema"].(map[string]any)["properties"].(map[string]any)["timeout_seconds"].(map[string]any)
	if wait["default"] != float64(300) || wait["maximum"] != float64(1800) {
		t.Errorf("timeout_seconds %v", wait)
	}
}

func TestSubmit(t *testing.T) {
	f, c := startAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, 201, api.JobView{ID: "job-1", ParentID: "me", State: "queued"})
	})
	p := serve(t, c)
	p.init()
	m, isErr := p.call("job_submit", `{"prompt":"do it","workdir":"/w","expected_duration":"30m","max_runtime":"1h","extra_env":["A=1"]}`)
	if isErr || m["id"] != "job-1" || m["parent_id"] != "me" || m["state"] != "queued" {
		t.Errorf("%v %v", m, isErr)
	}
	want := `POST /v1/jobs {"expected_duration":"30m","max_runtime":"1h","spec":{"dir":"/w","prompt":"do it","extra_env":["A=1"]}}`
	if got := f.requests(); len(got) != 1 || got[0] != want {
		t.Errorf("requests %q\nwant %q", got, want)
	}
}

func TestStatus(t *testing.T) {
	f, c := startAPI(t, jobIn("running"))
	p := serve(t, c)
	p.init()
	if m, isErr := p.call("job_status", `{"id":"j1"}`); isErr || m["state"] != "running" {
		t.Errorf("%v %v", m, isErr)
	}
	if got := f.requests(); !reflect.DeepEqual(got, []string{"GET /v1/jobs/j1"}) {
		t.Errorf("requests %q", got)
	}
}

func TestEvents(t *testing.T) {
	long := strings.Repeat("é", maxEventDetail)
	f, c := startAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("kind") == "nudge" {
			answer(w, 200, []api.EventView{})
			return
		}
		evs := make([]api.EventView, api.MaxEventsFiltered+5) // more than the daemon would send
		for i := range evs {
			evs[i] = api.EventView{ID: int64(i + 1), JobID: "j1", Kind: "state", Detail: long}
		}
		w.Header().Set(api.MoreEventsHeader, "7")
		answer(w, 200, evs)
	})
	p := serve(t, c)
	p.init()
	m, isErr := p.call("job_events", `{"id":"j1"}`)
	evs, _ := m["events"].([]any)
	if isErr || len(evs) != api.MaxEventsFiltered || m["more"] != float64(12) {
		t.Fatalf("%d events, more %v, error %v", len(evs), m["more"], isErr)
	}
	if d := evs[0].(map[string]any)["detail"].(string); len(d) > maxEventDetail || !strings.HasSuffix(d, "…") {
		t.Errorf("detail of %d bytes", len(d))
	}
	m, isErr = p.call("job_events", `{"id":"j1","after":42,"kind":"nudge"}`)
	if evs, ok := m["events"].([]any); isErr || !ok || len(evs) != 0 || m["more"] != float64(0) {
		t.Errorf("%v", m)
	}
	want := []string{"GET /v1/jobs/j1/events?after=0", "GET /v1/jobs/j1/events?after=42&kind=nudge"}
	if got := f.requests(); !reflect.DeepEqual(got, want) {
		t.Errorf("requests %q", got)
	}
}

func TestAPIErrors(t *testing.T) {
	var code int
	var mu sync.Mutex
	msg := strings.Repeat("x", 4000)
	_, c := startAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch code {
		case 200:
			io.WriteString(w, "not json")
		default:
			answer(w, code, api.Error{Error: msg, RetryAfter: 9})
		}
	})
	p := serve(t, c)
	p.init()
	calls := map[string]string{
		"job_submit": `{"prompt":"p","workdir":"/w"}`, "job_status": `{"id":"j1"}`,
		"job_wait": `{"id":"j1"}`, "job_events": `{"id":"j1"}`,
	}
	for tool, args := range calls {
		for _, status := range []int{404, 403, 429, 500, 200} {
			mu.Lock()
			code = status
			mu.Unlock()
			m, isErr := p.call(tool, args)
			text, _ := m["error"].(string)
			if !isErr {
				t.Errorf("%s %d: not an error: %v", tool, status, m)
			}
			switch status {
			case 404:
				if text != "not found" || m["status"] != float64(404) {
					t.Errorf("%s 404: %v", tool, m)
				}
			case 200:
				if text != "invalid answer from the daemon" {
					t.Errorf("%s: %v", tool, m)
				}
			default:
				if len(text) > maxDaemonMessage || !strings.HasPrefix(text, "xxx") || m["status"] != float64(status) {
					t.Errorf("%s %d: %d bytes, %v", tool, status, len(text), m["status"])
				}
				if status == 429 && m["retry_after_seconds"] != float64(9) {
					t.Errorf("%s 429: %v", tool, m["retry_after_seconds"])
				}
			}
		}
	}
}

func TestDaemonUnreachable(t *testing.T) {
	c := api.NewClient(filepath.Join(t.TempDir(), "none.sock"))
	p := serve(t, c)
	p.init()
	if m, isErr := p.call("job_status", `{"id":"j1"}`); !isErr || m["error"] != "cannot reach the daemon" {
		t.Errorf("%v", m)
	}
}

// Bad arguments never reach the daemon. The ids "." and ".." would otherwise be
// redirected to other routes.
func TestBadArguments(t *testing.T) {
	f, c := startAPI(t, jobIn("done"))
	p := serve(t, c)
	p.init()
	for _, tc := range [][2]string{
		{"job_status", `{}`}, {"job_status", `{"id":""}`}, {"job_status", `{"id":"."}`}, {"job_status", `{"id":".."}`},
		{"job_status", `{"id":"a/b"}`}, {"job_status", `{"id":"../accounts"}`}, {"job_status", `{"id":"a?x=1"}`},
		{"job_status", `{"id":5}`}, {"job_status", `{"id":null}`}, {"job_status", `{"ID":"j1"}`},
		{"job_status", `{"id":"j1","extra":1}`}, {"job_events", `{"id":".."}`}, {"job_wait", `{"id":"."}`},
		{"job_submit", `{"prompt":"p"}`}, {"job_submit", `{"workdir":"/w"}`}, {"job_submit", `{"prompt":"","workdir":"/w"}`},
		{"job_submit", `{"prompt":"p","workdir":"/w","parent_id":"x"}`}, {"job_submit", `{"prompt":"p","workdir":"/w","account":"x"}`},
		{"job_submit", `{"prompt":"p","workdir":"/w","extra_env":"A=1"}`}, {"job_submit", `{"prompt":"p","workdir":"/w","extra_env":[1]}`},
		{"job_submit", `{"prompt":"p","workdir":"/w","extra_env":null}`},
		{"job_submit", `{"prompt":"p","workdir":"/w","max_runtime":"` + strings.Repeat("1", 100) + `"}`},
		{"job_wait", `{"id":"j1","timeout_seconds":0}`}, {"job_wait", `{"id":"j1","timeout_seconds":1801}`},
		{"job_wait", `{"id":"j1","timeout_seconds":1.5}`}, {"job_wait", `{"id":"j1","timeout_seconds":"5"}`},
		{"job_events", `{"id":"j1","after":-1}`}, {"job_events", `{"id":"j1","kind":""}`},
		{"job_events", `{"id":"j1","kind":"State"}`}, {"job_events", `{"id":"j1","limit":1}`},
	} {
		if m, isErr := p.call(tc[0], tc[1]); !isErr || m["error"] == "" {
			t.Errorf("%s %s: accepted: %v", tc[0], tc[1], m)
		}
	}
	for _, line := range []string{
		callLine(1, "job_kill", `{"id":"j1"}`),
		callLine(2, "job_status", `[]`), callLine(3, "job_status", `null`),
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":[]}`,
	} {
		if r := p.do(line); r.Error == nil || r.Error.Code != codeInvalidParams {
			t.Errorf("%s: %+v", line, r)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests reached the daemon: %q", got)
	}
}

func TestWaitReturnsOnStates(t *testing.T) {
	for _, state := range []string{"done", "failed", "cancelled", "overrun", "waiting_reset"} {
		var mu sync.Mutex
		n := 0
		_, c := startAPI(t, func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			n++
			s := "running"
			if n > 3 {
				s = state
			}
			mu.Unlock()
			answer(w, 200, api.JobView{ID: "j1", State: s})
		})
		p := serve(t, c)
		p.init()
		m, isErr := p.call("job_wait", `{"id":"j1","timeout_seconds":30}`)
		j, _ := m["job"].(map[string]any)
		if isErr || m["timed_out"] != false || j["state"] != state {
			t.Errorf("%s: %v", state, m)
		}
	}
	for _, state := range []string{"queued", "running", "stalled", "suspended_limit", "paused"} {
		if waitOver(state) {
			t.Errorf("job_wait must not end on %s", state)
		}
	}
}

func TestWaitTimesOutWithBackoff(t *testing.T) {
	f, c := startAPI(t, jobIn("running"))
	p := serve(t, c, func(s *Server) { s.pollMin, s.pollMax = 20*time.Millisecond, 200*time.Millisecond })
	p.init()
	start := time.Now()
	m, isErr := p.call("job_wait", `{"id":"j1","timeout_seconds":1}`)
	j, _ := m["job"].(map[string]any)
	if isErr || m["timed_out"] != true || j["state"] != "running" {
		t.Errorf("%v", m)
	}
	if d := time.Since(start); d < time.Second || d > 4*time.Second {
		t.Errorf("returned after %s", d)
	}
	// 20, 40, 80, 160, then 200 ms: about 8 polls in a second, never a busy loop.
	if n := len(f.requests()); n < 3 || n > 10 {
		t.Errorf("%d polls", n)
	}
	if d := New(c, "v"); d.pollMin != time.Second || d.pollMax != 10*time.Second {
		t.Errorf("default backoff %s..%s", d.pollMin, d.pollMax)
	}
}

func TestWaitTimesOutOnAHungDaemon(t *testing.T) {
	release := make(chan struct{})
	_, c := startAPI(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	p := serve(t, c)
	p.init()
	m, isErr := p.call("job_wait", `{"id":"j1","timeout_seconds":1}`)
	if _, has := m["job"]; isErr || m["timed_out"] != true || has {
		t.Errorf("%v %v", m, isErr)
	}
}

func TestOtherToolsTimeOutOnAHungDaemon(t *testing.T) {
	release := make(chan struct{})
	_, c := startAPI(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	p := serve(t, c, func(s *Server) { s.requestTimeout = 20 * time.Millisecond })
	p.init()
	if m, isErr := p.call("job_status", `{"id":"j1"}`); !isErr || m["error"] != "the daemon did not answer in time" {
		t.Errorf("%v", m)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func TestCancellation(t *testing.T) {
	f, c := startAPI(t, jobIn("running"))
	p := serve(t, c)
	p.init()
	p.send(`{"jsonrpc":"2.0","id":"w1","method":"tools/call","params":{"name":"job_wait","arguments":{"id":"j1","timeout_seconds":1800}}}`)
	waitFor(t, "polling", func() bool { return len(f.requests()) > 2 })
	// A second request with the same id is refused while the first runs.
	if r := p.do(`{"jsonrpc":"2.0","id":"w1","method":"tools/call","params":{"name":"job_status","arguments":{"id":"j1"}}}`); r.Error == nil || r.Error.Code != codeInvalidRequest {
		t.Errorf("duplicate id: %+v", r)
	}
	// Cancelling an unknown id, or without one, does nothing.
	p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"other"}}`)
	p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled"}`)
	p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"w1","reason":"stop"}}`)
	// The cancelled call gets no answer: the next one is the ping's.
	if r := p.do(`{"jsonrpc":"2.0","id":9,"method":"ping"}`); string(r.ID) != "9" {
		t.Errorf("got %s", r.ID)
	}
	time.Sleep(50 * time.Millisecond) // a request in flight at the cancel may still arrive
	n := len(f.requests())
	time.Sleep(50 * time.Millisecond)
	if got := len(f.requests()); got != n {
		t.Errorf("still polling: %d then %d", n, got)
	}
	p.close()
	if line, ok := <-p.lines; ok {
		t.Errorf("unexpected answer %q", line)
	}
}

func TestConcurrentCallLimitAndShutdown(t *testing.T) {
	_, c := startAPI(t, jobIn("running"))
	p := serve(t, c)
	p.init()
	for i := range maxInFlight {
		p.send(callLine(100+i, "job_wait", `{"id":"j1","timeout_seconds":1800}`))
	}
	r := p.do(callLine(999, "job_status", `{"id":"j1"}`))
	if m, isErr := toolText(t, r); !isErr || m["error"] != "too many tool calls in progress" || string(r.ID) != "999" {
		t.Errorf("%v", m)
	}
	p.close() // stdin ends: the waits are cancelled, Serve returns
}

// stuckWriter is a client that does not read: writes block until it is released.
type stuckWriter struct{ release chan struct{} }

func (w stuckWriter) Write(b []byte) (int, error) {
	<-w.release
	return len(b), nil
}

func TestUnreadOutputBoundsGoroutines(t *testing.T) {
	f, c := startAPI(t, jobIn("done"))
	const calls = 4 * maxInFlight
	w := stuckWriter{release: make(chan struct{})}
	inR, inW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- New(c, "v").Serve(context.Background(), inR, w) }()
	// Each call is sent only after the one before it reached the daemon, so the
	// tools finish one by one and only their unwritten answers can hold the limit.
	var sent atomic.Int32
	go func() {
		defer inW.Close()
		for i := range calls {
			line := `{"jsonrpc":"2.0","id":` + strconv.Itoa(i+1) +
				`,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
				`"io.modelcontextprotocol/clientCapabilities":{}},"name":"job_status","arguments":{"id":"j1"}}}` + "\n"
			if _, err := io.WriteString(inW, line); err != nil {
				return
			}
			sent.Add(1)
			select {
			case <-w.release: // the client reads again: no more pacing
				continue
			default:
			}
			for deadline := time.Now().Add(time.Second); len(f.requests()) <= i && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(5 * time.Millisecond) // let the tool return
		}
	}()

	goroutines := func() int {
		buf := make([]byte, 8<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "created by github.com/swapos-dev/swapos/internal/mcp.(*session).callTool")
	}
	// Wait until no more input is taken.
	last := int32(-1)
	for n := sent.Load(); n != last; n = sent.Load() {
		last = n
		time.Sleep(1500 * time.Millisecond)
	}
	if n, g := len(f.requests()), goroutines(); n > maxInFlight || g > maxInFlight || last >= calls {
		t.Errorf("%d calls and %d goroutines (%d of %d lines taken) while the client does not read, want at most %d",
			n, g, last, calls, maxInFlight)
	}
	close(w.release)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestMalformedAndUnknown(t *testing.T) {
	f, c := startAPI(t, jobIn("done"))
	p := serve(t, c)
	p.init()
	for _, tc := range []struct {
		line string
		code int
		id   string
	}{
		{`{`, codeParse, "null"},
		{`hello`, codeParse, "null"},
		{`{"jsonrpc":"2.0","id":1,"method":"ping"} {}`, codeParse, "null"},
		{strings.Repeat("[", 100000), codeParse, "null"},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, codeInvalidRequest, "null"},
		{`[]`, codeInvalidRequest, "null"},
		{`null`, codeInvalidRequest, "null"},
		{`"x"`, codeInvalidRequest, "null"},
		{`{}`, codeInvalidRequest, "null"},
		{`{"id":3,"method":"ping"}`, codeInvalidRequest, "3"},
		{`{"jsonrpc":"1.0","id":3,"method":"ping"}`, codeInvalidRequest, "3"},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, codeInvalidRequest, "null"},
		{`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, codeInvalidRequest, "null"},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, codeInvalidRequest, "null"},
		{`{"jsonrpc":"2.0","id":4}`, codeInvalidRequest, "4"},
		{`{"jsonrpc":"2.0","id":4,"method":7}`, codeInvalidRequest, "4"},
		{`{"jsonrpc":"2.0","id":4,"METHOD":"ping"}`, codeInvalidRequest, "4"},
		{`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`, codeMethodNotFound, "5"},
		{`{"jsonrpc":"2.0","id":6,"method":"` + strings.Repeat("m", 5000) + `"}`, codeMethodNotFound, "6"},
		{`{"jsonrpc":"2.0","id":7,"method":"ping","params":1}`, codeInvalidParams, "7"},
	} {
		r := p.do(tc.line)
		if r.Error == nil || r.Error.Code != tc.code || string(r.ID) != tc.id || len(r.Error.Message) > 200 {
			t.Errorf("%.80s: id %s error %+v, want %d id %s", tc.line, r.ID, r.Error, tc.code, tc.id)
		}
	}
	// Blank lines, notifications and responses get no answer; CRLF is accepted.
	p.send("")
	p.send(`{"jsonrpc":"2.0","method":"notifications/unknown"}`)
	p.send(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"job_submit","arguments":{"prompt":"p","workdir":"/w"}}}`)
	p.send(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	p.send(`{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"}}`)
	if r := p.do("{\"jsonrpc\":\"2.0\",\"id\":\"a\\nb\",\"method\":\"ping\"}\r"); r.Error != nil || string(r.ID) != `"a\nb"` {
		t.Errorf("ping: %+v", r)
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests %q", got)
	}
}

func TestOversizeLine(t *testing.T) {
	_, c := startAPI(t, jobIn("done"))
	p := serve(t, c)
	p.init()
	pad := func(n int) string {
		const head, tail = `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"`, `"}}`
		return head + strings.Repeat("a", n-len(head)-len(tail)) + tail
	}
	if r := p.do(pad(MaxLine)); r.Error != nil {
		t.Errorf("a line of exactly the limit: %+v", r.Error)
	}
	for _, n := range []int{MaxLine + 1, 3 * MaxLine} {
		if r := p.do(pad(n)); r.Error == nil || r.Error.Code != codeInvalidRequest || string(r.ID) != "null" {
			t.Errorf("%d bytes: %+v", n, r)
		}
		if r := p.do(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); r.Error != nil || string(r.ID) != "2" {
			t.Errorf("after %d bytes: %+v", n, r)
		}
	}
}

func TestReadLineDoesNotKeepAnOversizeLine(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 1000)+"\nok\ntail"), 16)
	for _, want := range []struct {
		line string
		long bool
		err  error
	}{{"", true, nil}, {"ok\n", false, nil}, {"tail", false, io.EOF}} {
		line, long, err := readLine(r, 100)
		if string(line) != want.line || long != want.long || err != want.err {
			t.Errorf("%q %v %v, want %+v", line, long, err, want)
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestServeEndsWhenOutputFails(t *testing.T) {
	_, c := startAPI(t, jobIn("done"))
	err := New(c, "v").Serve(context.Background(), strings.NewReader(initLine+"\n"+initLine+"\n"), brokenWriter{})
	if err != io.ErrClosedPipe {
		t.Errorf("err = %v", err)
	}
}

func FuzzParseMessage(f *testing.F) {
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		m, err := parseMessage(line)
		if m.id != nil && !json.Valid(m.id) {
			t.Fatalf("invalid id %q", m.id)
		}
		if err == nil && m.id != nil && m.method == "" {
			t.Fatalf("an id without a method and without an error: %q", line)
		}
	})
}

var seeds = []string{
	initLine, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	callLine(2, "job_status", `{"id":"j1"}`), callLine(3, "job_submit", `{"prompt":"p","workdir":"/w","extra_env":["A=1"]}`),
	callLine(4, "job_wait", `{"id":"..","timeout_seconds":1e9}`), callLine(5, "job_events", `{"id":"j","after":-1,"kind":"x"}`),
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
	`[]`, `{}`, `null`, `{`, ``, `{"id":"\ud800","jsonrpc":"2.0","method":"ping"}`, "\xff\xfe",
}

// FuzzServe feeds arbitrary input to a whole session: it must not panic, and
// every line it writes must be a JSON object. No daemon listens.
func FuzzServe(f *testing.F) {
	for _, s := range seeds {
		f.Add([]byte(initLine + "\n" + s + "\n"))
	}
	c := api.NewClient("/nonexistent/swapos.sock")
	f.Fuzz(func(t *testing.T, in []byte) {
		var out bytes.Buffer // writes are serialized by the session
		s := New(c, "v")
		s.pollMin, s.pollMax = time.Millisecond, time.Millisecond
		if err := s.Serve(context.Background(), bytes.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(out.String()) {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil || m["jsonrpc"] != "2.0" {
				t.Fatalf("bad output line %q: %v", line, err)
			}
		}
	})
}
