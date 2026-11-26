package api

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
)

// ---- finding 2: a failed accept must not end the server ----

type flakyListener struct {
	net.Listener
	fails atomic.Int32
	err   error
}

func (f *flakyListener) Accept() (net.Conn, error) {
	if f.fails.Add(-1) >= 0 {
		return nil, f.err
	}
	return f.Listener.Accept()
}

func TestJobListenerSurvivesAcceptErrors(t *testing.T) {
	for name, err := range map[string]error{
		"EMFILE":       &net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.EMFILE)},
		"ENFILE":       &net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.ENFILE)},
		"ECONNABORTED": &net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.ECONNABORTED)},
	} {
		t.Run(name, func(t *testing.T) {
			l, path := unixPair(t)
			fl := &flakyListener{Listener: l, err: err}
			fl.fails.Store(3)
			id := &Identifier{CgroupRoot: "/swapos",
				Open:       func(net.Conn, Peer) (PidFD, error) { return weakFD{true}, nil },
				ReadCgroup: func(int32) ([]byte, error) { return []byte("0::/swapos/j\n"), nil }}
			jl := NewJobListener(fl, id, ConnLimits{}, nil)
			defer jl.Close()
			c, derr := net.Dial("unix", path)
			if derr != nil {
				t.Fatal(derr)
			}
			defer c.Close()
			got := make(chan error, 1)
			go func() {
				ac, aerr := jl.Accept()
				if ac != nil {
					ac.Close()
				}
				got <- aerr
			}()
			select {
			case aerr := <-got:
				if aerr != nil {
					t.Fatalf("Accept returned %v after temporary errors", aerr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no connection after the temporary errors")
			}
		})
	}
}

func TestJobListenerStopsOnlyWhenClosed(t *testing.T) {
	l, _ := unixPair(t)
	jl := NewJobListener(l, &Identifier{}, ConnLimits{}, nil)
	res := make(chan error, 1)
	go func() { _, err := jl.Accept(); res <- err }()
	time.Sleep(50 * time.Millisecond)
	jl.Close()
	select {
	case err := <-res:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Close = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
}

// ---- finding 4: audit quota ----

func TestAuditQuotaIsNotRefilledByIdleness(t *testing.T) {
	clk := clock.NewFake(time.Unix(1_900_000_000, 0))
	q := &auditQuota{clk: clk, jobs: map[string]*auditBucket{}}
	q.admit("j")
	q.add("j", auditByteQuota)
	for i := 0; i < 3; i++ { // a week of quiet, with the sweep running
		clk.Advance(48 * time.Hour)
		if msg, _ := q.admit("j"); !strings.Contains(msg, "quota") {
			t.Fatalf("after %d idle days the quota was refilled: %q", (i+1)*2, msg)
		}
	}
	// A bucket that spent nothing is forgotten, and the sweep does not run on every call.
	q.admit("idle")
	clk.Advance(48 * time.Hour)
	q.admit("other")
	if _, ok := q.jobs["idle"]; ok {
		t.Error("an idle empty bucket was kept")
	}
	if _, ok := q.jobs["j"]; !ok {
		t.Error("the spent bucket was dropped")
	}
	swept := q.swept
	clk.Advance(time.Second)
	q.admit("other")
	if !q.swept.Equal(swept) {
		t.Error("swept again within a minute")
	}
}

func TestAuditChargesTheStoredLine(t *testing.T) {
	f, _ := treeFake(t)
	clk := clock.NewFake(time.Unix(1_900_000_000, 0))
	h := jobHandler(f, JobSocketConfig{Clock: clk}, WithAudit(&memAudit{}))
	// "<" is 1 byte in the body and 6 (<) in the stored line: 4000 of them
	// are a 4 KB body and a 24 KB record. The quota counts the record.
	body := `{"decision":"allow","time":"2026-01-01T00:00:00Z","reason":"` + strings.Repeat("<", 4000) + `"}`
	n := 0
	for ; n < 5000; n++ {
		if n%50 == 0 {
			clk.Advance(10 * time.Second) // stay inside the rate limit
		}
		r := callAs(h, "mid", "POST", "/v1/audit", body)
		if r.code == 429 && strings.Contains(r.body, "quota") {
			break
		}
		if r.code != 204 {
			t.Fatalf("record %d: %d %s", n, r.code, r.body)
		}
	}
	// 8 MiB / ~24 KB is about 350 records; counting the 4 KB body would allow 2000.
	if n < 250 || n > 450 {
		t.Errorf("quota ended after %d records, want about 350 (the stored size is charged)", n)
	}
}

func TestAuditKeyForUnidentifiedCallers(t *testing.T) {
	ctx := context.Background()
	if k := auditKey(ctx, Caller{Job: "j"}); k != "j" {
		t.Error(k)
	}
	if k := auditKey(ctx, Caller{Job: "j", Weak: true}); k != "weak:j" {
		t.Error(k)
	}
	if k := auditKey(ctx, Caller{}); k != "unknown" {
		t.Error(k)
	}
	if k := auditKey(context.WithValue(ctx, peerKey{}, Peer{UID: 1234, PID: 5, Known: true}), Caller{}); k != "uid:1234" {
		t.Error(k)
	}
}

// ---- finding 5: weak callers ----

func TestWeakCallerAuditIsUnverifiedAndHasItsOwnQuota(t *testing.T) {
	f, _ := treeFake(t)
	a := &memAudit{}
	h := jobHandler(f, JobSocketConfig{Clock: clock.NewFake(time.Unix(1_900_000_000, 0))}, WithAudit(a))
	body := `{"decision":"allow","time":"2026-01-01T00:00:00Z"}`
	weak := func() resp {
		req := newReq("POST", "/v1/audit", body)
		return serve(h, req.WithContext(WithCaller(req.Context(), Caller{Job: "mid", Weak: true})))
	}
	if r := weak(); r.code != 204 {
		t.Fatal(r.code, r.body)
	}
	if got := a.recs[0]; got.JobID != "mid" || !got.Unverified {
		t.Errorf("weak record = %+v, want unverified", got)
	}
	// It burns its own burst, not the real job's.
	for weak().code == 204 {
	}
	if r := callAs(h, "mid", "POST", "/v1/audit", body); r.code != 204 {
		t.Errorf("the real job's audit was spent by a weak caller: %d", r.code)
	}
	if got := a.recs[len(a.recs)-1]; got.Unverified {
		t.Errorf("an exact caller's record is marked unverified: %+v", got)
	}
}

// ---- finding 6: values and the wider deny list ----

func TestChildEnvValuesMustMatchAndInterpreterVarsAreDenied(t *testing.T) {
	if msg := checkChildEnv([]string{"PYTHONPATH=/job-written"}, []string{"PYTHONPATH=/opt/x"}); msg == "" {
		t.Error("PYTHONPATH accepted")
	}
	if msg := checkChildEnv([]string{"MYVAR=/job-written"}, []string{"MYVAR=/opt/x"}); !strings.Contains(msg, "must be the calling job's own") {
		t.Errorf("a different value: %q", msg)
	}
	if msg := checkChildEnv([]string{"MYVAR=/opt/x"}, []string{"MYVAR=/opt/x"}); msg != "" {
		t.Errorf("the same value: %q", msg)
	}
	for _, k := range []string{"PYTHONPATH", "PYTHONSTARTUP", "pythonhome", "RUBYOPT", "RUBYLIB", "PERL5OPT", "PERL5LIB", "JAVA_TOOL_OPTIONS",
		"_JAVA_OPTIONS", "JDK_JAVA_OPTIONS", "PROMPT_COMMAND", "SHELLOPTS", "BASHOPTS", "PS4", "NLSPATH", "MALLOC_CONF", "MALLOC_PERTURB_",
		"HOSTALIASES", "RES_OPTIONS", "GOFLAGS", "GOENV"} {
		if !deniedChildEnv(k) {
			t.Errorf("%s is not denied", k)
		}
	}
}
