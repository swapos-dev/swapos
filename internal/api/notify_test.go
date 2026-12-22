package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

func eventIDs(t *testing.T, body string) []int64 {
	t.Helper()
	var evs []EventView
	if err := json.Unmarshal([]byte(body), &evs); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	ids := []int64{}
	for _, e := range evs {
		ids = append(ids, e.ID)
	}
	return ids
}

func TestEventFilter(t *testing.T) {
	f, _ := treeFake(t)
	for i := 1; i <= 250; i++ {
		kind := job.EvChild
		if i%2 == 0 {
			kind = job.EvState
		}
		f.events["mid"] = append(f.events["mid"], job.Event{ID: int64(i), JobID: "mid", Kind: kind})
	}
	admin := NewHandler(f, nil, "v")
	jobs := jobHandler(f, JobSocketConfig{})
	for name, h := range map[string]http.Handler{"admin": admin, "job": jobs} {
		get := func(q string) resp { return callAs(h, "mid", "GET", "/v1/jobs/mid/events"+q, "") }
		for _, c := range []struct {
			q           string
			n           int
			first, last int64
			more        string
		}{
			{"", 250, 1, 250, ""}, // unfiltered: unchanged
			{"?after=0", 100, 1, 100, "150"},
			{"?after=240", 10, 241, 250, ""},
			{"?kind=child", 100, 1, 199, "25"},
			{"?kind=child&after=244", 3, 245, 249, ""},
			{"?kind=nudge", 0, 0, 0, ""},
			{"?after=9999", 0, 0, 0, ""},
		} {
			r := get(c.q)
			if r.code != 200 {
				t.Fatalf("%s %q: %d %s", name, c.q, r.code, r.body)
			}
			ids := eventIDs(t, r.body)
			if len(ids) != c.n || (c.n > 0 && (ids[0] != c.first || ids[len(ids)-1] != c.last)) || r.hdr.Get(MoreEventsHeader) != c.more {
				t.Errorf("%s %q: %d events %v, more %q", name, c.q, len(ids), ids, r.hdr.Get(MoreEventsHeader))
			}
		}
		for _, q := range []string{"?after=-1", "?after=x", "?after=", "?kind=", "?kind=Child", "?kind=a%20b"} {
			if r := get(q); r.code != 400 {
				t.Errorf("%s %q: %d", name, q, r.code)
			}
		}
	}
}

// The filter does not widen what a job can see: a second job gets 404.
func TestEventFilterKeepsTheOwnTreeScope(t *testing.T) {
	f, _ := treeFake(t)
	f.events["mid"] = []job.Event{{ID: 1, JobID: "mid", Kind: job.EvChild, Detail: "secret"}}
	h := jobHandler(f, JobSocketConfig{})
	for _, who := range []string{"other", "otherkid", "leaf"} {
		for _, q := range []string{"", "?after=0", "?kind=child", "?after=0&kind=child", "?after=bad"} {
			if r := callAs(h, who, "GET", "/v1/jobs/mid/events"+q, ""); r.code != 404 {
				t.Errorf("%s %q: %d %s", who, q, r.code, r.body)
			}
		}
	}
	if r := callAs(h, "", "GET", "/v1/jobs/mid/events?kind=child", ""); r.code != 403 {
		t.Errorf("no job: %d", r.code)
	}
}

func TestNotificationsRoute(t *testing.T) {
	f, _ := treeFake(t)
	var got string
	src := func(_ context.Context, after int64, newest bool, limit int) ([]job.Event, error) {
		got = fmt.Sprint(after, newest, limit)
		return []job.Event{{ID: 7, JobID: "root", Kind: job.EvState, Detail: "d"}}, nil
	}
	h := NewHandler(f, nil, "v", WithNotifications(src))
	for q, want := range map[string]string{
		"": "0 true 100", "?after=0": "0 false 100", "?after=5&limit=3": "5 false 3", "?limit=999999": "0 true 1000",
	} {
		r := callAs(h, "", "GET", "/v1/notifications"+q, "")
		if r.code != 200 || got != want || len(eventIDs(t, r.body)) != 1 {
			t.Errorf("%q: %d, source got %q want %q", q, r.code, got, want)
		}
	}
	for _, q := range []string{"?after=-1", "?after=x", "?limit=0", "?limit=x"} {
		if r := callAs(h, "", "GET", "/v1/notifications"+q, ""); r.code != 400 {
			t.Errorf("%q: %d", q, r.code)
		}
	}
	if r := callAs(NewHandler(f, nil, "v"), "", "GET", "/v1/notifications", ""); r.code != 501 {
		t.Errorf("without a source: %d", r.code)
	}
	// Never on the job socket, not even with the source configured.
	jh := jobHandler(f, JobSocketConfig{}, WithNotifications(src))
	for _, who := range []string{"", "root", "leaf"} {
		if r := callAs(jh, who, "GET", "/v1/notifications", ""); r.code != 403 {
			t.Errorf("job socket %q: %d", who, r.code)
		}
	}
}

// A job below a cancelled or failed ancestor still runs (cancel does not
// cascade) but may not submit.
func TestChildSubmitRefusedBelowAStoppedAncestor(t *testing.T) {
	for _, c := range []struct {
		job   string
		state job.State
		code  int
	}{
		{"root", job.Cancelled, 409}, {"root", job.Failed, 409}, {"mid", job.Cancelled, 409}, {"mid", job.Failed, 409},
		{"root", job.Done, 201}, {"root", job.Paused, 201}, {"other", job.Cancelled, 201},
	} {
		f, dir := treeFake(t)
		f.jobs[c.job].State = c.state
		h := jobHandler(f, JobSocketConfig{})
		r := callAs(h, "leaf", "POST", "/v1/jobs", fmt.Sprintf(`{"spec":{"dir":%q,"prompt":"p"}}`, dir))
		if r.code != c.code {
			t.Errorf("%s %s: %d %s, want %d", c.job, c.state, r.code, r.body, c.code)
		}
		if c.code == 409 && (!strings.Contains(r.body, "ancestor") || len(f.jobs) != 5) {
			t.Errorf("%s %s: %d jobs, %s", c.job, c.state, len(f.jobs), r.body)
		}
	}
}

// idleRuntime runs nothing: the jobs here are only queued, and a kill stops them.
type idleRuntime struct{ supervisor.Runtime }

func (idleRuntime) Stop(context.Context, *job.Job) error { return nil }

type quietNotifier struct{}

func (quietNotifier) Notify(context.Context, string, job.Event) error { return nil }

// A kill over the job socket is the caller's own doing: its direct child's event
// is not reported back to it. A kill of a grandchild is news for the job between,
// and an admin kill is news for the parent.
func TestJobKillIsNotReportedToTheKiller(t *testing.T) {
	ctx := context.Background()
	st, err := job.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, j := range [][2]string{{"p", ""}, {"a", "p"}, {"b", "p"}, {"mid", "p"}, {"leaf", "mid"}} {
		if err := st.Save(ctx, &job.Job{ID: j[0], ParentID: j[1], State: job.Queued}); err != nil {
			t.Fatal(err)
		}
	}
	sup := supervisor.New(supervisor.DefaultConfig(), st, clock.Real{}, nil, idleRuntime{}, quietNotifier{})
	jobs := NewJobHandler(Combine(sup, st), "v", JobSocketConfig{Cgroups: true})
	for _, id := range []string{"a", "leaf"} {
		if r := callAs(jobs, "p", "POST", "/v1/jobs/"+id+"/kill", `{"reason":"enough"}`); r.code != 200 {
			t.Fatalf("%s: %d %s", id, r.code, r.body)
		}
	}
	if r := callAs(NewHandler(Combine(sup, st), nil, "v"), "", "POST", "/v1/jobs/b/kill", ""); r.code != 200 {
		t.Fatalf("admin kill: %d %s", r.code, r.body)
	}
	for parent, want := range map[string]string{"p": "child.self:a child:b", "mid": "child:leaf"} {
		evs, err := st.Events(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range evs {
			id, _, _ := strings.Cut(e.Detail, ":")
			got = append(got, e.Kind+":"+id)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: events %v, want %s", parent, got, want)
		}
	}
}
