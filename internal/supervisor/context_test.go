package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

func (e *env) kindCount(id, kind string) int {
	e.t.Helper()
	evs, err := e.store.Events(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func (e *env) session(id string) string {
	e.t.Helper()
	j, err := e.store.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j.Session
}

// ctxJob submits a job on session s1 with a 200k window and returns its observation.
func (e *env) ctxJob(tokens int64) *Observation {
	e.submit(Spec{ID: "a", Session: "s1"})
	o := e.obs("a")
	o.ContextTokens, o.ContextWindow = tokens, 200_000
	return o
}

func TestContextBelowSoftDoesNothing(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(139_000) // 69.5%
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.kindCount("a", job.EvContextSoft) != 0 || e.rt.count("handoff") != 0 {
		t.Fatalf("unexpected context action: %v", e.rt.calls)
	}
}

func TestContextSoftEventOnce(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(150_000) // 75%
	for i := 0; i < 3; i++ {
		o.LastProgress = e.clk.Now()
		e.step(time.Minute)
	}
	if n := e.kindCount("a", job.EvContextSoft); n != 1 {
		t.Fatalf("soft events = %d, want 1", n)
	}
	if e.kindCount("a", job.EvContextHard) != 0 || e.rt.count("handoff") != 0 {
		t.Fatal("soft must not hard-record or hand off")
	}
	if !e.nt.has("parent<-a:context.soft:session=s1 tokens=150000 window=200000") {
		t.Fatalf("parent not told: %v", e.nt.got)
	}
}

func TestContextHardWhileToolRunningWaitsForGrace(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(190_000) // 95%
	o.ToolRunning, o.Busy, o.ToolStartedAt = true, true, e.clk.Now()
	o.LastProgress = e.clk.Now()

	e.step(time.Minute)
	if e.kindCount("a", job.EvContextHard) != 1 || e.rt.count("handoff") != 0 {
		t.Fatalf("want hard recorded, no handoff yet: %v", e.rt.calls)
	}
	o.LastProgress = e.clk.Now()
	e.step(8 * time.Minute) // 8 min after hard < 10 min grace
	o.LastProgress = e.clk.Now()
	if e.rt.count("handoff") != 0 {
		t.Fatal("handoff before grace elapsed")
	}
	e.step(2 * time.Minute) // 10 min after hard
	if e.rt.count("handoff") != 1 {
		t.Fatalf("want handoff after grace: %v", e.rt.calls)
	}
	if n := e.kindCount("a", job.EvContextHard); n != 1 {
		t.Fatalf("hard events = %d, want 1", n)
	}
}

func TestContextHardIdleWithoutHandoffWaitsForGrace(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(185_000) // 92.5%, no tool running, agent has not written its handoff
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.rt.count("handoff") != 0 {
		t.Fatal("handed off before the agent could write its handoff")
	}
	o.LastProgress = e.clk.Now()
	e.step(5 * time.Minute)
	if e.rt.count("handoff") != 0 {
		t.Fatal("handed off before grace")
	}
	o.LastProgress = e.clk.Now()
	e.step(5 * time.Minute) // 10 min after hard
	if e.rt.count("handoff") != 1 {
		t.Fatalf("want fallback handoff after grace: %v", e.rt.calls)
	}
}

func TestContextHardReadyButToolRunningWaits(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(185_000)
	o.HandoffReady = true
	o.ToolRunning, o.Busy, o.ToolStartedAt = true, true, e.clk.Now()
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.rt.count("handoff") != 0 {
		t.Fatal("handed off during a tool call")
	}
	o.ToolRunning, o.Busy = false, false
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.rt.count("handoff") != 1 {
		t.Fatalf("want handoff once the tool finished: %v", e.rt.calls)
	}
}

func TestContextHardIdleHandsOffOnce(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(185_000) // 92.5%
	o.HandoffReady = true
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)

	if e.rt.count("handoff") != 1 || e.session("a") != "s2" {
		t.Fatalf("want one handoff to s2, got %v session=%s", e.rt.calls, e.session("a"))
	}
	evs, _ := e.store.Events(e.ctx, "a")
	var ho *job.Event
	for i := range evs {
		if evs[i].Kind == job.EvContextHandoff {
			ho = &evs[i]
		}
	}
	if ho == nil || ho.Detail != "old=s1 new=s2" {
		t.Fatalf("handoff event = %+v", ho)
	}
	if !e.nt.has("parent<-a:context.handoff:old=s1 new=s2") {
		t.Fatalf("parent not told: %v", e.nt.got)
	}

	// The stale observation (still over the threshold) is now a different
	// session: a new soft/hard cycle, but the same session is never handed off twice.
	j, _ := e.store.Get(e.ctx, "a")
	j.Session = "s1"
	if err := e.store.Save(e.ctx, j); err != nil {
		t.Fatal(err)
	}
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.rt.count("handoff") != 1 {
		t.Fatalf("second handoff for the same session: %v", e.rt.calls)
	}
}

func TestContextLimitTakesPrecedence(t *testing.T) {
	e := newEnv(t)
	o := e.ctxJob(195_000)
	o.LimitHit, o.ResetAt = true, e.clk.Now().Add(time.Hour)
	e.step(time.Minute)
	if e.state("a") != job.SuspendedLimit {
		t.Fatalf("state = %s", e.state("a"))
	}
	if e.rt.count("handoff") != 0 || e.kindCount("a", job.EvContextSoft) != 0 {
		t.Fatalf("context guard ran despite the limit: %v", e.rt.calls)
	}
}

func TestContextUnknownWindowIgnored(t *testing.T) {
	e := newEnv(t)
	e.submit(Spec{ID: "a", Session: "s1"})
	o := e.obs("a")
	o.ContextTokens = 999_999 // window 0: unknown
	o.LastProgress = e.clk.Now()
	e.step(time.Minute)
	if e.rt.count("handoff") != 0 || strings.Contains(strings.Join(e.nt.got, "|"), "context.") {
		t.Fatal("unknown window must not trigger the guard")
	}
}
