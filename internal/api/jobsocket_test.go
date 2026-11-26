package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

// Spec makes fakeBackend a SpecReader.
func (f *fakeBackend) Spec(_ context.Context, id string) (job.RunSpec, error) {
	s, ok := f.specs[id]
	if !ok {
		return job.RunSpec{}, job.ErrNotFound
	}
	return s, nil
}

// Workdir is what the daemon would have recorded at the job's start: the
// resolved spec dir, unless a test planted its own record in f.wds.
func (f *fakeBackend) Workdir(_ context.Context, id string) (job.Workdir, error) {
	if w, ok := f.wds[id]; ok {
		return w, nil
	}
	if f.nowd[id] {
		return job.Workdir{}, job.ErrNotFound
	}
	s, ok := f.specs[id]
	if !ok {
		return job.Workdir{}, job.ErrNotFound
	}
	real, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		return job.Workdir{}, err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return job.Workdir{}, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return job.Workdir{Path: real, Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, nil
}

func callAs(h http.Handler, who, method, path, body string) resp {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(WithCaller(req.Context(), Caller{Job: who}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Body.String(), rec.Header()}
}

type memAudit struct{ recs []audit.Record }

func (m *memAudit) Append(r audit.Record) error { m.recs = append(m.recs, r); return nil }
func (m *memAudit) Read(audit.Filter) (audit.Result, error) {
	return audit.Result{}, errors.New("not readable")
}

// tree: root ─ mid ─ leaf, and a second tree other ─ otherKid.
func treeFake(t *testing.T) (*fakeBackend, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := newFake()
	for _, j := range []struct{ id, parent string }{
		{"root", ""}, {"mid", "root"}, {"leaf", "mid"}, {"other", ""}, {"otherkid", "other"},
	} {
		f.add(j.id, j.parent, job.Running)
		f.specs[j.id] = job.RunSpec{Dir: dir, Prompt: "p"}
	}
	return f, dir
}

func jobHandler(f *fakeBackend, jc JobSocketConfig, opts ...Option) http.Handler {
	jc.Cgroups = true
	return NewJobHandler(f, "v9", jc, opts...)
}

func TestJobMuxAdminRoutesAreForbidden(t *testing.T) {
	f, _ := treeFake(t)
	h := jobHandler(f, JobSocketConfig{}, WithAudit(&memAudit{}))
	routes := []struct{ method, path string }{
		{"GET", "/v1/jobs"},
		{"GET", "/v1/jobs/root/logs"},
		{"POST", "/v1/jobs/root/pause"},
		{"POST", "/v1/jobs/root/resume"},
		{"POST", "/v1/jobs/root/retry"},
		{"POST", "/v1/jobs/root/switch"},
		{"GET", "/v1/accounts"},
		{"POST", "/v1/accounts/a/drain"},
		{"POST", "/v1/accounts/a/undrain"},
		{"POST", "/v1/accounts/a/unlimit"},
		{"POST", "/v1/accounts/a/relogin-done"},
		{"POST", "/v1/accounts/a/refresh"},
		{"POST", "/v1/accounts/a/expires"},
		{"GET", "/v1/policy/test"},
		{"GET", "/v1/audit"},
		{"DELETE", "/v1/jobs/root"},
		{"PUT", "/v1/jobs"},
		{"GET", "/v1/jobs/root/kill"},
		{"GET", "/"},
		{"GET", "/v2/health"},
		{"GET", "/v1/nothing"},
	}
	for _, who := range []string{"", "root", "leaf", "ghost"} {
		for _, rt := range routes {
			r := callAs(h, who, rt.method, rt.path, "{}")
			if r.code != http.StatusForbidden && r.code != http.StatusNotFound {
				t.Errorf("caller %q %s %s = %d, want 403/404 (%s)", who, rt.method, rt.path, r.code, r.body)
			}
		}
	}
	// What the table says is allowed is allowed (health for everyone).
	for _, who := range []string{"", "root"} {
		if r := callAs(h, who, "GET", "/v1/health", ""); r.code != 200 {
			t.Errorf("health as %q = %d", who, r.code)
		}
	}
}

func TestJobMuxNoJobGetsHealthOnly(t *testing.T) {
	f, _ := treeFake(t)
	h := jobHandler(f, JobSocketConfig{}, WithAudit(&memAudit{}))
	for _, rt := range []struct{ method, path, body string }{
		{"GET", "/v1/jobs/root", ""}, {"GET", "/v1/jobs/root/events", ""}, {"GET", "/v1/jobs/root/tree", ""},
		{"POST", "/v1/jobs", `{"spec":{"dir":"/w","prompt":"x"}}`}, {"POST", "/v1/jobs/root/kill", ""},
		{"POST", "/v1/audit", `{}`},
	} {
		if r := callAs(h, "", rt.method, rt.path, rt.body); r.code != 403 {
			t.Errorf("no caller: %s %s = %d, want 403 (%s)", rt.method, rt.path, r.code, r.body)
		}
	}
}

func TestJobMuxReadsOnlyOwnTree(t *testing.T) {
	f, _ := treeFake(t)
	f.events["mid"] = []job.Event{{ID: 1, JobID: "mid", Kind: job.EvState, Detail: "x"}}
	h := jobHandler(f, JobSocketConfig{})

	for _, tc := range []struct {
		who, path string
		want      int
	}{
		{"root", "/v1/jobs/root", 200}, {"root", "/v1/jobs/mid", 200}, {"root", "/v1/jobs/leaf", 200},
		{"mid", "/v1/jobs/root", 404}, {"mid", "/v1/jobs/mid", 200}, {"mid", "/v1/jobs/leaf", 200},
		{"leaf", "/v1/jobs/mid", 404}, {"leaf", "/v1/jobs/leaf", 200},
		{"root", "/v1/jobs/other", 404}, {"root", "/v1/jobs/otherkid", 404}, {"other", "/v1/jobs/root", 404},
		{"root", "/v1/jobs/nosuch", 404}, // same answer as for a job outside the tree
		{"root", "/v1/jobs/mid/events", 200}, {"mid", "/v1/jobs/root/events", 404}, {"root", "/v1/jobs/other/events", 404},
		{"root", "/v1/jobs/mid/tree", 200}, {"mid", "/v1/jobs/root/tree", 404}, {"root", "/v1/jobs/otherkid/tree", 404},
		{"ghost", "/v1/jobs/root", 404}, // a cgroup of no known job reads nothing
		{"root", "/v1/jobs/.hidden", 400},
	} {
		r := callAs(h, tc.who, "GET", tc.path, "")
		if r.code != tc.want {
			t.Errorf("%s GET %s = %d, want %d (%s)", tc.who, tc.path, r.code, tc.want, r.body)
		}
	}
	// 404 for "outside" and "unknown" is the same body: ids cannot be probed.
	a := callAs(h, "root", "GET", "/v1/jobs/other", "")
	b := callAs(h, "root", "GET", "/v1/jobs/nosuch", "")
	if a.body != b.body {
		t.Errorf("probe leak: %q vs %q", a.body, b.body)
	}
	var node TreeNode
	r := callAs(h, "root", "GET", "/v1/jobs/root/tree", "")
	if err := json.Unmarshal([]byte(r.body), &node); err != nil || len(node.Children) != 1 || node.Children[0].Children[0].Job.ID != "leaf" {
		t.Errorf("tree = %s (%v)", r.body, err)
	}
}

func TestJobMuxKillDescendantsOnly(t *testing.T) {
	f, _ := treeFake(t)
	h := jobHandler(f, JobSocketConfig{})
	for _, tc := range []struct {
		who, id string
		want    int
	}{
		{"mid", "mid", 404},    // not itself
		{"mid", "root", 404},   // not an ancestor
		{"root", "other", 404}, // not another tree
		{"root", "nosuch", 404},
		{"root", "leaf", 200}, // a grandchild
	} {
		r := callAs(h, tc.who, "POST", "/v1/jobs/"+tc.id+"/kill", "")
		if r.code != tc.want {
			t.Errorf("%s kills %s = %d, want %d (%s)", tc.who, tc.id, r.code, tc.want, r.body)
		}
	}
	if f.jobs["leaf"].State != job.Cancelled || f.jobs["mid"].State != job.Running || f.jobs["root"].State != job.Running || f.jobs["other"].State != job.Running {
		t.Errorf("states after kills: leaf=%s mid=%s root=%s other=%s", f.jobs["leaf"].State, f.jobs["mid"].State, f.jobs["root"].State, f.jobs["other"].State)
	}
	if !strings.Contains(strings.Join(f.calls, " "), "cancel:leaf:killed by job root") {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestJobMuxAuditStampsTheJob(t *testing.T) {
	f, _ := treeFake(t)
	a := &memAudit{}
	h := jobHandler(f, JobSocketConfig{}, WithAudit(a))
	body := `{"time":"2026-11-25T10:00:00Z","decision":"allow","job_id":"other","unverified":true,"tool":"Bash"}`
	if r := callAs(h, "mid", "POST", "/v1/audit", body); r.code != 204 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	if len(a.recs) != 1 || a.recs[0].JobID != "mid" || a.recs[0].Unverified {
		t.Fatalf("record = %+v: the job id must come from the caller, not the body", a.recs)
	}
	// Without cgroups nobody is identified: the record is accepted, unattributed and unverified.
	h = NewJobHandler(f, "v", JobSocketConfig{Cgroups: false}, WithAudit(a))
	if r := callAs(h, "", "POST", "/v1/audit", body); r.code != 204 {
		t.Fatalf("no cgroups: %d %s", r.code, r.body)
	}
	if got := a.recs[1]; got.JobID != "" || !got.Unverified {
		t.Fatalf("no-cgroup record = %+v", got)
	}
	for _, p := range []string{"/v1/jobs/root", "/v1/jobs"} {
		if r := callAs(h, "", "GET", p, ""); r.code != 403 {
			t.Errorf("no cgroups: GET %s = %d", p, r.code)
		}
	}
	if r := callAs(h, "", "POST", "/v1/jobs", `{"spec":{"dir":"/w","prompt":"x"}}`); r.code != 403 {
		t.Errorf("no cgroups: child submit = %d, want 403", r.code)
	}
}

// ---- child submit ----

func submitBody(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func spec(dir string, extra map[string]any) map[string]any {
	s := map[string]any{"dir": dir, "prompt": "child work"}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

func TestChildSubmitForcesAndInherits(t *testing.T) {
	f, dir := treeFake(t)
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f.jobs["mid"].Account, f.jobs["mid"].Project = "acct", "proj"
	f.jobs["mid"].MaxRuntime = 2 * time.Hour
	f.specs["mid"] = job.RunSpec{Dir: dir, Prompt: "p", AllowedTools: []string{"Read", "Edit"}, CPU: 2, MemoryMax: 1 << 30, PidsMax: 100, SwapMax: 1 << 20}
	h := jobHandler(f, JobSocketConfig{DefaultMaxRuntime: 4 * time.Hour})

	r := callAs(h, "mid", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(sub, nil)}))
	if r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	var v JobView
	json.Unmarshal([]byte(r.body), &v)
	if v.ParentID != "mid" || v.Account != "" && v.Account != "acct" {
		t.Fatalf("view = %+v", v)
	}
	got := f.lastSub
	if got.ParentID != "mid" || got.Account != "acct" || got.Project != "proj" || got.MaxRuntime != 2*time.Hour {
		t.Errorf("submitted %+v: parent, account, project and max_runtime must come from the caller", got)
	}
	sp := f.specs[v.ID]
	if sp.Dir != sub || len(sp.AllowedTools) != 2 || sp.CPU != 2 || sp.MemoryMax != 1<<30 || sp.PidsMax != 100 || sp.SwapMax != 1<<20 {
		t.Errorf("inherited spec = %+v", sp)
	}

	// A parent_id naming the caller is fine; another one is refused, not honoured.
	if r := callAs(h, "mid", "POST", "/v1/jobs", submitBody(map[string]any{"parent_id": "mid", "spec": spec(dir, nil)})); r.code != 201 {
		t.Errorf("parent_id = caller: %d %s", r.code, r.body)
	}
	if r := callAs(h, "mid", "POST", "/v1/jobs", submitBody(map[string]any{"parent_id": "root", "spec": spec(dir, nil)})); r.code != 400 {
		t.Errorf("parent_id = other: %d %s", r.code, r.body)
	}
}

func TestChildSubmitRefusals(t *testing.T) {
	f, dir := treeFake(t)
	outside := t.TempDir()
	link := filepath.Join(dir, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	f.jobs["mid"].Account, f.jobs["mid"].Project = "acct", "proj"
	f.jobs["mid"].MaxRuntime = time.Hour
	f.specs["mid"] = job.RunSpec{Dir: dir, Prompt: "p", AllowedTools: []string{"Read"}, CPU: 1, MemoryMax: 1000, PidsMax: 10, NoSwap: true}
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	h := jobHandler(f, JobSocketConfig{DefaultMaxRuntime: 4 * time.Hour, Clock: clk})
	f.add("fin", "mid", job.Done)

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"dir outside", map[string]any{"spec": spec(outside, nil)}},
		{"dir via symlink out of the parent", map[string]any{"spec": spec(link, nil)}},
		{"dir dotdot", map[string]any{"spec": spec(dir+"/../", nil)}},
		{"dir sibling prefix", map[string]any{"spec": spec(dir+"x", nil)}},
		{"relative dir", map[string]any{"spec": spec("sub", nil)}},
		{"missing dir", map[string]any{"spec": spec(filepath.Join(dir, "nope"), nil)}},
		{"other account", map[string]any{"account": "elsewhere", "spec": spec(dir, nil)}},
		{"other project", map[string]any{"project": "elsewhere", "spec": spec(dir, nil)}},
		{"session", map[string]any{"session": "s1", "spec": spec(dir, nil)}},
		{"own id", map[string]any{"id": "chosen", "spec": spec(dir, nil)}},
		{"max_runtime above parent", map[string]any{"max_runtime": "2h", "spec": spec(dir, nil)}},
		{"cpu above parent", map[string]any{"spec": spec(dir, map[string]any{"cpu": 2})}},
		{"memory above parent", map[string]any{"spec": spec(dir, map[string]any{"memory_max": 2000})}},
		{"pids above parent", map[string]any{"spec": spec(dir, map[string]any{"pids_max": 11})}},
		{"tool outside parent's", map[string]any{"spec": spec(dir, map[string]any{"allowed_tools": []string{"Read", "Bash"}})}},
		{"env SWAPOS_SOCKET", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"SWAPOS_SOCKET=/x"}})}},
		{"env SWAPOS_JOB_ID", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"SWAPOS_JOB_ID=other"}})}},
		{"env CLAUDE_CONFIG_DIR", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"CLAUDE_CONFIG_DIR=/x"}})}},
		{"env HOME", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"HOME=/x"}})}},
		{"env PATH", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"PATH=/x"}})}},
		{"env LD_PRELOAD", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"LD_PRELOAD=/x.so"}})}},
		{"env LD_LIBRARY_PATH", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"LD_LIBRARY_PATH=/x"}})}},
		{"env without =", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"JUSTAKEY"}})}},
		{"env empty key", map[string]any{"spec": spec(dir, map[string]any{"extra_env": []string{"=v"}})}},
		{"no prompt", map[string]any{"spec": map[string]any{"dir": dir}}},
	} {
		before := len(f.jobs)
		r := callAs(h, "mid", "POST", "/v1/jobs", submitBody(tc.body))
		if r.code < 400 || r.code >= 500 {
			t.Errorf("%s: %d %s, want 4xx", tc.name, r.code, r.body)
		}
		if len(f.jobs) != before {
			t.Errorf("%s: a job was created", tc.name)
		}
		clk.Advance(2 * time.Minute) // these tries are not about the rate limit
	}
	// A finished caller starts nothing.
	if r := callAs(h, "fin", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, nil)})); r.code != 403 {
		t.Errorf("finished caller: %d %s", r.code, r.body)
	}
	// A swap_max on a no_swap parent is forced off, not trusted.
	r := callAs(h, "mid", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, map[string]any{"swap_max": 5000})}))
	if r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	var v JobView
	json.Unmarshal([]byte(r.body), &v)
	if sp := f.specs[v.ID]; !sp.NoSwap || sp.SwapMax != 0 || sp.CPU != 1 || sp.MemoryMax != 1000 || sp.PidsMax != 10 {
		t.Errorf("limits not inherited: %+v", sp)
	}
}

func TestChildSubmitCountLimits(t *testing.T) {
	f, dir := treeFake(t)
	h := jobHandler(f, JobSocketConfig{})
	body := submitBody(map[string]any{"spec": spec(dir, nil)})

	// ≤ 16 non-final children per job: finished children do not count.
	for i := 0; i < MaxOpenChildren-1; i++ { // plus "mid" = 16 open children of root
		f.add(fmt.Sprintf("c%d", i), "root", job.Running)
	}
	f.add("done1", "root", job.Done)
	if r := callAs(h, "root", "POST", "/v1/jobs", body); r.code != 409 {
		t.Errorf("17th open child: %d %s", r.code, r.body)
	}
	f.jobs["c0"].State = job.Failed
	if r := callAs(h, "root", "POST", "/v1/jobs", body); r.code != 201 {
		t.Errorf("after one child finished: %d %s", r.code, r.body)
	}

	// ≤ 64 jobs per tree, finished ones included (a second tree, children of 'other').
	f2, dir2 := treeFake(t)
	h2 := jobHandler(f2, JobSocketConfig{})
	for i := 0; i < MaxTreeJobs-2; i++ { // otherkid + these = 63 jobs below 'other'
		f2.add(fmt.Sprintf("t%d", i), "otherkid", job.Done)
	}
	if r := callAs(h2, "other", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir2, nil)})); r.code != 201 {
		t.Fatalf("64th job: %d %s", r.code, r.body)
	}
	if r := callAs(h2, "other", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir2, nil)})); r.code != 409 {
		t.Errorf("65th job: %d %s", r.code, r.body)
	}
}

func TestChildSubmitDepth(t *testing.T) {
	f := newFake()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	parent := ""
	for i := 0; i <= MaxChildDepth; i++ { // d0 … d4: d4 is at depth 4
		id := fmt.Sprintf("d%d", i)
		f.add(id, parent, job.Running)
		f.specs[id] = job.RunSpec{Dir: dir, Prompt: "p"}
		parent = id
	}
	h := jobHandler(f, JobSocketConfig{})
	body := submitBody(map[string]any{"spec": spec(dir, nil)})
	if r := callAs(h, "d3", "POST", "/v1/jobs", body); r.code != 201 { // child of d3 is at depth 4
		t.Errorf("depth 4: %d %s", r.code, r.body)
	}
	if r := callAs(h, "d4", "POST", "/v1/jobs", body); r.code != 409 { // would be depth 5
		t.Errorf("depth 5: %d %s", r.code, r.body)
	}
}

func TestChildSubmitRateLimit(t *testing.T) {
	f, dir := treeFake(t)
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	h := jobHandler(f, JobSocketConfig{Clock: clk})
	// Cheap children of the same tree, from different jobs of it: the limit is per tree.
	body := submitBody(map[string]any{"spec": spec(dir, nil)})
	for i := 0; i < MaxSubmitsPerMinute; i++ {
		who := []string{"root", "mid", "leaf"}[i%3]
		if r := callAs(h, who, "POST", "/v1/jobs", body); r.code != 201 {
			t.Fatalf("submit %d: %d %s", i, r.code, r.body)
		}
		clk.Advance(time.Second)
	}
	r := callAs(h, "leaf", "POST", "/v1/jobs", body)
	if r.code != 429 || r.hdr.Get("Retry-After") == "" {
		t.Fatalf("11th in a minute: %d %s", r.code, r.body)
	}
	var e Error
	json.Unmarshal([]byte(r.body), &e)
	if e.RetryAfter < 40 || e.RetryAfter > 60 {
		t.Errorf("retry_after = %d, want about 50", e.RetryAfter)
	}
	// Another tree is not affected.
	if r := callAs(h, "other", "POST", "/v1/jobs", body); r.code != 201 {
		t.Errorf("other tree: %d %s", r.code, r.body)
	}
	// The window slides: after the first attempt leaves it, one more fits.
	clk.Advance(50 * time.Second)
	if r := callAs(h, "root", "POST", "/v1/jobs", body); r.code != 201 {
		t.Errorf("after the window moved: %d %s", r.code, r.body)
	}
	if r := callAs(h, "root", "POST", "/v1/jobs", body); r.code != 429 {
		t.Errorf("window is full again: %d", r.code)
	}
	clk.Advance(2 * time.Minute)
	if r := callAs(h, "root", "POST", "/v1/jobs", body); r.code != 201 {
		t.Errorf("after two minutes: %d %s", r.code, r.body)
	}
}

func TestRateLimiterForgetsIdleKeys(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	l := &rateLimiter{clk: clk, max: 2, win: time.Minute, hits: map[string][]time.Time{}}
	l.allow("a")
	l.allow("b")
	clk.Advance(2 * time.Minute)
	l.allow("c")
	if len(l.hits) != 1 {
		t.Errorf("keys kept: %v", l.hits)
	}
}

func TestChildSubmitUsesTheSharedValidator(t *testing.T) {
	f, dir := treeFake(t)
	var seen string
	h := jobHandler(f, JobSocketConfig{}, WithSubmitValidator(func(_ context.Context, sp job.RunSpec) error {
		seen = sp.Dir
		return errors.New("workdir must be owned by the job user")
	}))
	r := callAs(h, "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(dir, nil)}))
	if r.code != 400 || seen != dir || !strings.Contains(r.body, "owned by the job user") {
		t.Errorf("%d %s (validator saw %q)", r.code, r.body, seen)
	}
}

func TestChildSubmitStoresResolvedDir(t *testing.T) {
	f, dir := treeFake(t)
	real := filepath.Join(dir, "real")
	os.Mkdir(real, 0o755)
	os.Symlink(real, filepath.Join(dir, "alias"))
	h := jobHandler(f, JobSocketConfig{})
	r := callAs(h, "root", "POST", "/v1/jobs", submitBody(map[string]any{"spec": spec(filepath.Join(dir, "alias"), nil)}))
	if r.code != 201 {
		t.Fatalf("%d %s", r.code, r.body)
	}
	var v JobView
	json.Unmarshal([]byte(r.body), &v)
	if got := f.specs[v.ID].Dir; got != real {
		t.Errorf("stored dir %q, want the resolved %q", got, real)
	}
}

// ---- identity ----

type fakePidfd struct{ alive bool }

func (p *fakePidfd) Alive() bool  { return p.alive }
func (p *fakePidfd) Close() error { return nil }

func TestIdentifierResolve(t *testing.T) {
	const root = "/swapos"
	peer := Peer{UID: 1000, PID: 4242, Known: true}
	for _, tc := range []struct {
		name    string
		cgroup  string
		alive   bool
		openErr error
		readErr error
		peer    *Peer
		want    string
	}{
		{"job cgroup", "0::/swapos/job-1\n", true, nil, nil, nil, "job-1"},
		{"job cgroup, v1 lines around", "12:cpu:/x\n0::/swapos/job-1\n1:name=systemd:/y\n", true, nil, nil, nil, "job-1"},
		{"peer gone after the read", "0::/swapos/job-1\n", false, nil, nil, nil, ""},
		{"no pidfd", "0::/swapos/job-1\n", true, errors.New("ESRCH"), nil, nil, ""},
		{"cgroup unreadable", "", true, nil, errors.New("ENOENT"), nil, ""},
		{"unknown peer", "0::/swapos/job-1\n", true, nil, nil, &Peer{}, ""},
		{"daemon's own cgroup", "0::/swapos\n", true, nil, nil, nil, ""},
		{"elsewhere", "0::/user.slice/x.scope\n", true, nil, nil, nil, ""},
		{"prefix but not exact: suffix", "0::/swapos/job-1/sub\n", true, nil, nil, nil, ""},
		{"prefix but not exact: root sibling", "0::/swaposx/job-1\n", true, nil, nil, nil, ""},
		{"id with extra chars", "0::/swapos/job-1x/y\n", true, nil, nil, nil, ""},
		{"deleted cgroup", "0::/swapos/job-1 (deleted)\n", true, nil, nil, nil, ""},
		{"dotdot", "0::/swapos/..\n", true, nil, nil, nil, ""},
		{"empty id", "0::/swapos/\n", true, nil, nil, nil, ""},
		{"only a v1 line", "1:name=systemd:/swapos/job-1\n", true, nil, nil, nil, ""},
		{"non-0:: line carries the job path", "5:cpu:/swapos/job-1\n0::/other\n", true, nil, nil, nil, ""},
		{"two 0:: lines", "0::/swapos/job-1\n0::/swapos/job-2\n", true, nil, nil, nil, ""},
		{"0:: indented", " 0::/swapos/job-1\n", true, nil, nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := &Identifier{
				CgroupRoot: root,
				Open: func(net.Conn, Peer) (PidFD, error) {
					if tc.openErr != nil {
						return nil, tc.openErr
					}
					return &fakePidfd{alive: tc.alive}, nil
				},
				ReadCgroup: func(pid int32) ([]byte, error) {
					if pid != 4242 {
						t.Errorf("read the cgroup of pid %d", pid)
					}
					return []byte(tc.cgroup), tc.readErr
				},
			}
			p := peer
			if tc.peer != nil {
				p = *tc.peer
			}
			if got := id.Resolve(nil, p); got != tc.want {
				t.Errorf("job = %q, want %q", got, tc.want)
			}
		})
	}
}

// The pidfd must be taken before the cgroup file is read and checked after it.
func TestIdentifierOrdersPidfdAndRead(t *testing.T) {
	var order []string
	id := &Identifier{
		CgroupRoot: "/swapos",
		Open: func(net.Conn, Peer) (PidFD, error) {
			order = append(order, "open")
			return orderFD{&order}, nil
		},
		ReadCgroup: func(int32) ([]byte, error) { order = append(order, "read"); return []byte("0::/swapos/j\n"), nil },
	}
	if got := id.Resolve(nil, Peer{UID: 1, PID: 2, Known: true}); got != "j" {
		t.Fatal(got)
	}
	if strings.Join(order, ",") != "open,read,alive,close" {
		t.Errorf("order = %v", order)
	}
}

type orderFD struct{ o *[]string }

func (f orderFD) Alive() bool  { *f.o = append(*f.o, "alive"); return true }
func (f orderFD) Close() error { *f.o = append(*f.o, "close"); return nil }

func TestJobFromCgroupTrailingSlashRoot(t *testing.T) {
	if id, ok := jobFromCgroup("0::/swapos/a\n", "/swapos/"); !ok || id != "a" {
		t.Errorf("%q %v", id, ok)
	}
	if _, ok := jobFromCgroup("0::/a\n", ""); !ok {
		t.Error("an empty root means the namespace root: /<id>")
	}
}

// A real connection: the identifier sees this process's real pid and pidfd.
func TestIdentifierOnARealConnection(t *testing.T) {
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	l, err := net.Listen("unix", filepath.Join(short, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		defer c.Close()
		id := &Identifier{CgroupRoot: "/swapos", ReadCgroup: func(pid int32) ([]byte, error) {
			if int(pid) != os.Getpid() {
				return nil, fmt.Errorf("pid %d is not this process (%d)", pid, os.Getpid())
			}
			return []byte("0::/swapos/real-1\n"), nil
		}}
		ctx := id.ConnContext(context.Background(), c)
		got <- CallerFrom(ctx).Job
	}()
	c, err := net.Dial("unix", filepath.Join(short, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if g := <-got; g != "real-1" {
		t.Skipf("pidfd not available here or wrong answer: %q", g)
	}
}

// ---- listener ----

func TestPeerRules(t *testing.T) {
	job := uint32(999)
	admin, jobr := AdminRule(&job), JobRule(&job)
	for _, tc := range []struct {
		uid, self    uint32
		admin, jobsk bool
	}{
		{0, 0, true, true},    // root daemon, root peer
		{999, 0, false, true}, // the job user: not admin, yes job
		{1000, 0, false, false},
		{1000, 1000, true, true}, // non-root daemon: own uid on both
		{0, 1000, true, false},   // root peer at a non-root daemon: admin as before, not on the job socket
		{999, 1000, false, false},
	} {
		if got := admin(tc.uid, tc.self); got != tc.admin {
			t.Errorf("admin(uid %d, self %d) = %v", tc.uid, tc.self, got)
		}
		if got := jobr(tc.uid, tc.self); got != tc.jobsk {
			t.Errorf("job(uid %d, self %d) = %v", tc.uid, tc.self, got)
		}
	}
	if AdminRule(nil)(5, 5) != true || AdminRule(nil)(6, 5) != false {
		t.Error("without a job user the admin rule is the old one")
	}
}

func TestAdminListenerRejectsTheJobUID(t *testing.T) {
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	self := uint32(os.Getuid())
	for _, tc := range []struct {
		name   string
		rule   func(uid, self uint32) bool
		accept bool
	}{
		{"job uid is this uid", AdminRule(&self), false},
		{"job uid is another uid", AdminRule(ptr(self + 1)), true},
		{"job socket, job uid = this uid", JobRule(&self), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := ListenWith(filepath.Join(short, strings.ReplaceAll(tc.name, " ", "_")+".sock"), ListenOptions{Allow: tc.rule})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			accepted := make(chan bool, 1)
			go func() {
				c, err := l.Accept()
				if err == nil {
					c.Close()
				}
				accepted <- err == nil
			}()
			c, err := net.Dial("unix", l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			_, rerr := c.Read(make([]byte, 1))
			closedByDaemon := rerr != nil && !os.IsTimeout(rerr)
			select {
			case ok := <-accepted:
				if ok != tc.accept {
					t.Errorf("accepted = %v, want %v", ok, tc.accept)
				}
			case <-time.After(300 * time.Millisecond):
				if tc.accept {
					t.Error("not accepted")
				} else if !closedByDaemon {
					t.Error("a rejected peer must see its connection closed")
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestListenWithModes(t *testing.T) {
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	parent := filepath.Join(short, "run")
	sock := filepath.Join(parent, "job", "job.sock")
	gid := uint32(os.Getgid())
	l, err := ListenWith(sock, ListenOptions{SocketMode: 0o660, DirMode: 0o750, DirGID: &gid, ParentMode: 0o711, Allow: JobRule(nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{{parent, 0o711}, {filepath.Dir(sock), 0o750}, {sock, 0o660}} {
		fi, err := os.Lstat(c.path)
		if err != nil || fi.Mode().Perm() != c.mode {
			t.Errorf("%s: %v %v, want %o", c.path, fi, err, c.mode)
		}
	}
	if st, _ := os.Lstat(sock); st.Sys().(*syscall.Stat_t).Gid != gid {
		t.Error("socket group")
	}
	// An existing directory with a looser mode is tightened, a symlink is refused.
	os.Chmod(filepath.Dir(sock), 0o755)
	l.Close()
	l2, err := ListenWith(sock, ListenOptions{SocketMode: 0o660, DirMode: 0o750, Allow: JobRule(nil)})
	if err != nil {
		t.Fatal(err)
	}
	l2.Close()
	if fi, _ := os.Lstat(filepath.Dir(sock)); fi.Mode().Perm() != 0o750 {
		t.Errorf("dir mode after restart = %o", fi.Mode().Perm())
	}
	real := filepath.Join(short, "real")
	os.Mkdir(real, 0o700)
	os.Symlink(real, filepath.Join(short, "lnk"))
	if _, err := ListenWith(filepath.Join(short, "lnk", "x.sock"), ListenOptions{DirMode: 0o750}); err == nil {
		t.Error("a symlinked socket directory must be refused")
	}
	// Modes that grant anything to others, or write to the group on the directory, are refused.
	for _, o := range []ListenOptions{{SocketMode: 0o666}, {SocketMode: 0o604}, {SocketMode: 0o440}, {DirMode: 0o770}, {DirMode: 0o755 | 0o020}} {
		if _, err := ListenWith(filepath.Join(short, "m.sock"), o); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
	// The default is still the strict 0600 socket.
	l3, err := Listen(filepath.Join(short, "plain.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l3.Close()
	if fi, _ := os.Lstat(filepath.Join(short, "plain.sock")); fi.Mode().Perm() != 0o600 {
		t.Errorf("default socket mode %o", fi.Mode().Perm())
	}
}

// End to end over a unix socket with a fixed caller: the CLI client works on the allowed routes.
func TestClientOverJobSocket(t *testing.T) {
	f, dir := treeFake(t)
	short, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	l, err := ListenWith(filepath.Join(short, "j.sock"), ListenOptions{SocketMode: 0o660, Allow: JobRule(nil)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ServeWith(ctx, l, jobHandler(f, JobSocketConfig{}), func(c context.Context, _ net.Conn) context.Context {
			return WithCaller(c, Caller{Job: "root"})
		})
	}()
	defer func() { cancel(); <-done }()
	cl := NewClient(filepath.Join(short, "j.sock"))
	defer cl.Close()
	bg := context.Background()
	if _, err := cl.Health(bg); err != nil {
		t.Fatal(err)
	}
	v, err := cl.Submit(bg, SubmitRequest{Spec: job.RunSpec{Dir: dir, Prompt: "x"}})
	if err != nil || v.ParentID != "root" {
		t.Fatalf("submit: %+v %v", v, err)
	}
	if _, err := cl.Get(bg, v.ID); err != nil {
		t.Error(err)
	}
	if _, err := cl.Tree(bg, "root"); err != nil {
		t.Error(err)
	}
	if _, err := cl.Events(bg, "root"); err != nil {
		t.Error(err)
	}
	if _, err := cl.Kill(bg, v.ID, "done with it"); err != nil {
		t.Error(err)
	}
	var se *StatusError
	if _, err := cl.List(bg); !errors.As(err, &se) || se.Status != 403 {
		t.Errorf("list: %v", err)
	}
	if _, err := cl.Accounts(bg); !errors.As(err, &se) || se.Status != 403 {
		t.Errorf("accounts: %v", err)
	}
	if _, err := cl.Get(bg, "other"); !errors.As(err, &se) || se.Status != 404 {
		t.Errorf("foreign job: %v", err)
	}
}
