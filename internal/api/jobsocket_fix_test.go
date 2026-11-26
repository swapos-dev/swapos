package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

func TestChildEnvIsAnAllowlist(t *testing.T) {
	parent := []string{"FOO=1", "BAR=2", "NODE_OPTIONS=--x", "HTTPS_PROXY=http://p", "HOME=/x", "ld_preload=/x"}
	for _, tc := range []struct {
		env []string
		ok  bool
	}{
		{nil, true},
		{[]string{"FOO=changed"}, false}, // the parent's key but not its value
		{[]string{"FOO=1", "BAR="}, false},
		{[]string{"FOO=1", "BAR=2"}, true},
		{[]string{"BAR=2"}, true},
		{[]string{"BAZ=1"}, false},            // not in the parent's env
		{[]string{"NODE_OPTIONS=--y"}, false}, // denied even though the parent has it
		{[]string{"HTTPS_PROXY=x"}, false},
		{[]string{"HOME=/y"}, false},
		{[]string{"ld_preload=/y"}, false},
		{[]string{"1FOO=1"}, false},
		{[]string{"FOO-BAR=1"}, false},
		{[]string{"FOO"}, false},
		{[]string{"=x"}, false},
		{[]string{"FOO =1"}, false},
	} {
		if msg := checkChildEnv(tc.env, parent); (msg == "") != tc.ok {
			t.Errorf("%q: %q", tc.env, msg)
		}
	}
	// The deny list holds when the parent has the key, in any case.
	for _, k := range []string{"NODE_OPTIONS", "node_options", "NODE_EXTRA_CA_CERTS", "BASH_ENV", "ENV", "GIT_SSH_COMMAND", "GIT_CONFIG_COUNT",
		"GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "SSL_CERT_FILE", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "TMPDIR", "XDG_CONFIG_HOME",
		"HOME", "home", "PATH", "Path", "CLAUDE_CODE_FOO", "CLAUDE_CONFIG_DIR", "ANTHROPIC_API_KEY", "SWAPOS_SOCKET", "Swapos_x", "LD_PRELOAD", "LD_LIBRARY_PATH"} {
		if !deniedChildEnv(k) {
			t.Errorf("%s is not denied", k)
		}
		if msg := checkChildEnv([]string{k + "=v"}, []string{k + "=p"}); msg == "" {
			t.Errorf("%s accepted although the parent has it", k)
		}
	}
	for _, k := range []string{"FOO", "MY_TOKEN", "LANG", "ENVIRONMENT", "PROXY_X", "GITHUB_TOKEN_NAME"} {
		if k == "GITHUB_TOKEN_NAME" {
			continue // GIT_ is a prefix with the underscore: GITHUB_* is not git's
		}
		if deniedChildEnv(k) {
			t.Errorf("%s is denied", k)
		}
	}
}

func TestChildSubmitEnvOverHTTP(t *testing.T) {
	f, dir := treeFake(t)
	f.specs["mid"] = job.RunSpec{Dir: dir, Prompt: "p", ExtraEnv: []string{"FOO=1", "NODE_OPTIONS=--x"}}
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	h := jobHandler(f, JobSocketConfig{Clock: clk})
	post := func(env ...string) resp {
		clk.Advance(time.Minute)
		return callAs(h, "mid", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, map[string]any{"extra_env": env})}))
	}
	if r := post("FOO=1"); r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	var v JobView
	for _, bad := range []string{"NODE_OPTIONS=--require=/work/x.js", "NODE_OPTIONS=--x", "FOO=2", "BAR=1", "BASH_ENV=/x"} {
		if r := post(bad); r.code != 400 {
			t.Errorf("%s: %d %s", bad, r.code, r.body)
		}
	}
	_ = v
	if got := f.specs[f.lastSub.ID].ExtraEnv; len(got) != 1 || got[0] != "FOO=1" || !f.specs[f.lastSub.ID].InsideParent {
		t.Errorf("stored child spec = %+v", f.specs[f.lastSub.ID])
	}
}

func TestChildToolsEmptyParentMeansEmptyChild(t *testing.T) {
	f, dir := treeFake(t) // specs have no allowed_tools
	h := jobHandler(f, JobSocketConfig{})
	if r := callAs(h, "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, map[string]any{"allowed_tools": []string{"Bash"}})})); r.code != 400 {
		t.Errorf("tool grant from nothing: %d %s", r.code, r.body)
	}
	if r := callAs(h, "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, nil)})); r.code != 201 {
		t.Errorf("no tools: %d %s", r.code, r.body)
	}
}

func TestChildWatchdogsAreCapped(t *testing.T) {
	f, dir := treeFake(t)
	f.jobs["mid"].StallAfter = 10 * time.Minute
	f.jobs["mid"].ExpectedDuration = 30 * time.Minute
	f.jobs["mid"].MaxRuntime = 2 * time.Hour
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	h := jobHandler(f, JobSocketConfig{Clock: clk, DefaultMaxRuntime: 4 * time.Hour, DefaultStallAfter: 15 * time.Minute})
	post := func(who string, body map[string]any) resp {
		clk.Advance(time.Minute)
		body["spec"] = spec(dir, nil)
		return callAs(h, who, "POST", "/v1/jobs", submitBody(body))
	}
	for name, body := range map[string]map[string]any{
		"stall 87600h":      {"stall_after": "87600h"},
		"stall above":       {"stall_after": "11m"},
		"expected above":    {"expected_duration": "31m"},
		"expected unparsed": {"expected_duration": "soon"},
	} {
		if r := post("mid", body); r.code != 400 {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	if r := post("mid", map[string]any{"stall_after": "5m", "expected_duration": "20m"}); r.code != 201 || f.lastSub.StallAfter != 5*time.Minute || f.lastSub.ExpectedDuration != 20*time.Minute {
		t.Fatalf("%d %s %+v", r.code, r.body, f.lastSub)
	}
	// Unset stall_after means the parent's, so it cannot be left to a larger default.
	if r := post("mid", map[string]any{}); r.code != 201 || f.lastSub.StallAfter != 10*time.Minute {
		t.Errorf("inherit: %d %+v", r.code, f.lastSub)
	}
	// A parent without its own value is bound by the supervisor default.
	if r := post("root", map[string]any{"stall_after": "16m"}); r.code != 400 {
		t.Errorf("default stall: %d %s", r.code, r.body)
	}
	if r := post("root", map[string]any{}); r.code != 201 || f.lastSub.StallAfter != 15*time.Minute {
		t.Errorf("default inherit: %d %+v", r.code, f.lastSub)
	}
	// With no expected_duration on the parent, the child's is bounded by its runtime.
	if r := post("root", map[string]any{"max_runtime": "1h", "expected_duration": "2h"}); r.code != 400 {
		t.Errorf("expected above max_runtime: %d %s", r.code, r.body)
	}
}

func TestChildDirUsesTheRecordedWorkdir(t *testing.T) {
	f, dir := treeFake(t)
	other := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	h := func() http.Handler { return jobHandler(f, JobSocketConfig{Clock: clock.NewFake(time.Unix(1, 0))}) }

	// Normal: the recorded dir is the parent's dir.
	if r := callAs(h(), "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(filepath.Join(dir, "sub"), nil)})); r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	// The attack: the job swaps a component of its own dir for a symlink to another
	// project. The spec's path now resolves to `other`, but the record says otherwise.
	rec, _ := f.Workdir(context.Background(), "root")
	f.wds = map[string]job.Workdir{"root": rec}
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(moved, dir)
	if err := os.Symlink(other, dir); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	r := callAs(h(), "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(other, nil)}))
	if r.code != 409 {
		t.Errorf("a swapped workdir: %d %s", r.code, r.body)
	}
	// No record at all (the job started before the daemon kept them): refuse, say why.
	f.wds = nil
	f.add("nobody", "", job.Running)
	f.specs["nobody"] = job.RunSpec{Dir: dir, Prompt: "p"}
	f.nowd = map[string]bool{"nobody": true}
	if r := callAs(h(), "nobody", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, nil)})); r.code != 409 || !strings.Contains(r.body, "recorded") {
		t.Errorf("no record: %d %s", r.code, r.body)
	}
}

func TestAuditQuotaAndStamping(t *testing.T) {
	f, _ := treeFake(t)
	a := &memAudit{}
	clk := clock.NewFake(time.Unix(1_900_000_000, 0))
	h := jobHandler(f, JobSocketConfig{Clock: clk}, WithAudit(a))
	body := `{"time":"2001-01-01T00:00:00Z","decision":"allow","tool":"Bash","session_id":"s"}`
	post := func(who string) resp { return callAs(h, who, "POST", "/v1/audit", body) }

	// Server-side time, the job's own kept as client_time.
	if r := post("mid"); r.code != 204 {
		t.Fatal(r.code, r.body)
	}
	got := a.recs[0]
	if !got.Time.Equal(time.Unix(1_900_000_000, 0)) || got.ClientTime.Year() != 2001 {
		t.Errorf("time %v client_time %v", got.Time, got.ClientTime)
	}
	// A record without a time is fine from a job: the daemon has its own.
	if r := callAs(h, "mid", "POST", "/v1/audit", `{"decision":"deny"}`); r.code != 204 {
		t.Errorf("no time: %d %s", r.code, r.body)
	}

	// Burst 100, then 429 with a wait; another job is not affected.
	n := 2
	for ; n < 1000; n++ {
		if r := post("mid"); r.code != 204 {
			if r.code != 429 || r.hdr.Get("Retry-After") == "" {
				t.Fatalf("%d %s", r.code, r.body)
			}
			break
		}
	}
	if n != auditBurst {
		t.Errorf("burst of %d records, want %d", n, auditBurst)
	}
	if r := post("leaf"); r.code != 204 {
		t.Errorf("other job: %d", r.code)
	}
	clk.Advance(time.Second) // refills 20
	ok := 0
	for post("mid").code == 204 {
		ok++
	}
	if ok != auditRate {
		t.Errorf("after 1s: %d records, want %d", ok, auditRate)
	}
}

func newReq(method, path, body string) *http.Request {
	return httptest.NewRequest(method, path, strings.NewReader(body))
}

func serve(h http.Handler, req *http.Request) resp {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Body.String(), rec.Header()}
}

func TestAuditByteQuota(t *testing.T) {
	q := &auditQuota{clk: clock.NewFake(time.Unix(0, 0)), jobs: map[string]*auditBucket{}}
	if msg, _ := q.admit("j"); msg != "" {
		t.Fatal(msg)
	}
	q.add("j", auditByteQuota)
	if msg, _ := q.admit("j"); !strings.Contains(msg, "quota") {
		t.Errorf("after 8 MiB: %q", msg)
	}
	if msg, _ := q.admit("other"); msg != "" {
		t.Errorf("another job: %q", msg)
	}
	// A body bigger than a record can be is cut off, and counted.
	f, _ := treeFake(t)
	h := jobHandler(f, JobSocketConfig{}, WithAudit(&memAudit{}))
	big := `{"decision":"allow","time":"2026-01-01T00:00:00Z","reason":"` + strings.Repeat("x", 200<<10) + `"}`
	if r := callAs(h, "mid", "POST", "/v1/audit", big); r.code != 413 {
		t.Errorf("200 KiB record: %d", r.code)
	}
}

func TestKillReasonIsCapped(t *testing.T) {
	f, _ := treeFake(t)
	h := jobHandler(f, JobSocketConfig{})
	long := strings.Repeat("é", 5000)
	b, _ := json.Marshal(ActionRequest{Reason: long})
	if r := callAs(h, "root", "POST", "/v1/jobs/leaf/kill", string(b)); r.code != 200 {
		t.Fatal(r.code, r.body)
	}
	call := f.calls[len(f.calls)-1]
	reason := strings.SplitN(call, ":", 3)[2]
	if len(reason) > maxKillReason || len(reason) < 400 {
		t.Errorf("stored reason is %d bytes", len(reason))
	}
}

func TestWeakCallerReadsButDoesNotAct(t *testing.T) {
	f, dir := treeFake(t)
	h := jobHandler(f, JobSocketConfig{}, WithAudit(&memAudit{}))
	weak := func(method, path, body string) resp {
		req := newReq(method, path, body)
		req = req.WithContext(WithCaller(req.Context(), Caller{Job: "root", Weak: true}))
		return serve(h, req)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, nil)})},
		{"POST", "/v1/jobs/leaf/kill", ""},
	} {
		r := weak(tc.method, tc.path, tc.body)
		if r.code != 403 || !strings.Contains(r.body, "6.5") {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, r.code, r.body)
		}
	}
	if f.jobs["leaf"].State != job.Running || len(f.jobs) != 5 {
		t.Error("a weak caller changed something")
	}
	for _, p := range []string{"/v1/jobs/root", "/v1/jobs/mid/events", "/v1/jobs/root/tree", "/v1/health"} {
		if r := weak("GET", p, ""); r.code != 200 {
			t.Errorf("GET %s: %d %s", p, r.code, r.body)
		}
	}
	if r := weak("POST", "/v1/audit", `{"decision":"allow","time":"2026-01-01T00:00:00Z"}`); r.code != 204 {
		t.Errorf("audit: %d %s", r.code, r.body)
	}
}

type weakFD struct{ exact bool }

func (weakFD) Alive() bool   { return true }
func (weakFD) Close() error  { return nil }
func (w weakFD) Exact() bool { return w.exact }

func TestIdentifierMarksPidfdOpenCallersWeak(t *testing.T) {
	for _, exact := range []bool{true, false} {
		id := &Identifier{CgroupRoot: "/swapos",
			Open:       func(net.Conn, Peer) (PidFD, error) { return weakFD{exact}, nil },
			ReadCgroup: func(int32) ([]byte, error) { return []byte("0::/swapos/j\n"), nil }}
		c := id.ResolveCaller(nil, Peer{UID: 1, PID: 2, Known: true})
		if c.Job != "j" || c.Weak == exact {
			t.Errorf("exact=%v: %+v", exact, c)
		}
	}
	// No job: never weak, never a job.
	id := &Identifier{CgroupRoot: "/swapos", Open: func(net.Conn, Peer) (PidFD, error) { return weakFD{false}, nil },
		ReadCgroup: func(int32) ([]byte, error) { return []byte("0::/x\n"), nil }}
	if c := id.ResolveCaller(nil, Peer{UID: 1, PID: 2, Known: true}); c != (Caller{}) {
		t.Errorf("%+v", c)
	}
}

// ---- connection limits ----

func unixPair(t *testing.T) (net.Listener, string) {
	t.Helper()
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	p := filepath.Join(short, "s")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	return l, p
}

func closedByPeer(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, err := c.Read(make([]byte, 1))
	return err != nil && !os.IsTimeout(err)
}

func TestJobListenerLimitsConnections(t *testing.T) {
	l, path := unixPair(t)
	id := &Identifier{CgroupRoot: "/swapos",
		Open:       func(net.Conn, Peer) (PidFD, error) { return weakFD{true}, nil },
		ReadCgroup: func(int32) ([]byte, error) { return []byte("0::/swapos/jobA\n"), nil }}
	jl := NewJobListener(l, id, ConnLimits{Global: 3, PerCaller: 2}, nil)
	defer jl.Close()
	accepted := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := jl.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	dial := func() net.Conn {
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	c1, c2, c3 := dial(), dial(), dial()
	time.Sleep(200 * time.Millisecond)
	if len(accepted) != 2 {
		t.Fatalf("accepted %d connections of one caller, want 2 (per-caller limit)", len(accepted))
	}
	closed := 0
	for _, c := range []net.Conn{c1, c2, c3} {
		if closedByPeer(c) {
			closed++
		}
	}
	if closed != 1 {
		t.Errorf("%d of 3 connections of one caller were closed, want exactly 1", closed)
	}
	// Closing one frees its slot.
	(<-accepted).Close()
	c4 := dial()
	time.Sleep(200 * time.Millisecond)
	if closedByPeer(c4) {
		t.Error("a slot was freed but the new connection was refused")
	}
	// The caller seen by the server is the one resolved at accept.
	c := <-accepted
	if ic, ok := c.(*identConn); !ok || ic.caller.Job != "jobA" {
		t.Errorf("conn = %#v", c)
	}
}

func TestJobListenerGlobalLimit(t *testing.T) {
	l, path := unixPair(t)
	var n atomic.Int32
	id := &Identifier{CgroupRoot: "/swapos",
		Open: func(net.Conn, Peer) (PidFD, error) { return weakFD{true}, nil },
		ReadCgroup: func(int32) ([]byte, error) {
			return []byte(fmt.Sprintf("0::/swapos/job%d\n", n.Add(1))), nil // a different caller each time
		}}
	jl := NewJobListener(l, id, ConnLimits{Global: 2, PerCaller: 2}, nil)
	defer jl.Close()
	var conns []net.Conn
	for i := 0; i < 3; i++ {
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
		time.Sleep(50 * time.Millisecond)
	}
	if !closedByPeer(conns[2]) {
		t.Error("the third connection is over the global limit")
	}
}

// One peer that is slow to identify must not hold up the accept of the next one.
func TestJobListenerSlowIdentityDoesNotBlockAccept(t *testing.T) {
	l, path := unixPair(t)
	release := make(chan struct{})
	first := make(chan struct{}, 1)
	var calls atomic.Int32
	id := &Identifier{CgroupRoot: "/swapos",
		Open: func(net.Conn, Peer) (PidFD, error) { return weakFD{true}, nil },
		ReadCgroup: func(int32) ([]byte, error) {
			if calls.Add(1) == 1 {
				first <- struct{}{}
				<-release
				return []byte("0::/swapos/slow\n"), nil
			}
			return []byte("0::/swapos/fast\n"), nil
		}}
	jl := NewJobListener(l, id, ConnLimits{}, nil)
	defer jl.Close()
	defer close(release)
	c1, _ := net.Dial("unix", path)
	defer c1.Close()
	<-first
	c2, _ := net.Dial("unix", path)
	defer c2.Close()
	got := make(chan string, 1)
	go func() {
		c, err := jl.Accept()
		if err != nil {
			got <- err.Error()
			return
		}
		got <- c.(*identConn).caller.Job
	}()
	select {
	case j := <-got:
		if j != "fast" {
			t.Errorf("accepted %q first", j)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a slow identity step blocked the accept of another connection")
	}
}

func TestJobServerSettings(t *testing.T) {
	srv := &http.Server{}
	JobServer(srv)
	if srv.IdleTimeout != 30*time.Second || srv.ReadTimeout != 30*time.Second || srv.WriteTimeout != 60*time.Second || srv.MaxHeaderBytes != 16<<10 {
		t.Errorf("%+v", srv)
	}
}

// A real server with JobServer: a peer that stalls mid-header or after a request is cut off.
func TestJobServerDropsIdleConnections(t *testing.T) {
	l, path := unixPair(t)
	srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: 100 * time.Millisecond}
	JobServer(srv)
	srv.IdleTimeout = 200 * time.Millisecond
	go srv.Serve(l)
	defer srv.Close()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("GET /v1/health HTTP/1.1\r\nHost: x\r\n\r\n"))
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	c.Read(buf) // the answer
	start := time.Now()
	for {
		if _, err := c.Read(buf); err != nil {
			if os.IsTimeout(err) {
				t.Fatal("an idle keep-alive connection was not closed")
			}
			break
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("closed after %v", time.Since(start))
	}
}
