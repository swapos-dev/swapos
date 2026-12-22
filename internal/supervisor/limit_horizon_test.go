package supervisor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
)

// claimRuntime answers CanResume like the Claude runtime does: an account a job
// was suspended on counts as free before its reset time only when the picker
// contradicts the limit. The reset time of the job is the claim.
type claimRuntime struct {
	fakeRuntime
	clk         *clock.Fake
	contradicts bool
}

func (r *claimRuntime) CanResume(_ context.Context, j *job.Job) bool {
	if j.ResetAt.After(r.clk.Now()) {
		return r.contradicts
	}
	return true
}

// realLimit drives a job against a limit that really lasts `lasts`: every launch
// before it ends hits it at once, stating the reset `stated` after the event
// (zero: none stated). With contradictAfter > 0 the picker contradicts the limit
// from that time on. It stops when the job has run past the end of the limit, or
// has failed, and returns the env and the time the job ran again (zero if never).
func realLimit(t *testing.T, lasts, stated, contradictAfter time.Duration) (*env, time.Time) {
	t.Helper()
	e := newEnv(t)
	rt := &claimRuntime{clk: e.clk}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	e.submit(Spec{ID: "a", MaxRuntime: 1000 * time.Hour})
	start := e.clk.Now()
	end := start.Add(lasts)
	o := e.obs("a")
	for e.clk.Now().Before(end.Add(DefaultLimitHorizon+time.Hour)) && e.state("a") != job.Failed {
		if e.state("a") == job.Running {
			if !e.clk.Now().Before(end) {
				o.LimitHit = false
				return e, e.clk.Now()
			}
			o.LimitHit, o.ResetAt = true, time.Time{}
			if stated != 0 {
				o.ResetAt = e.clk.Now().Add(stated)
			}
		}
		rt.contradicts = contradictAfter > 0 && e.clk.Now().Sub(start) >= contradictAfter
		e.step(30 * time.Second)
	}
	return e, time.Time{}
}

// F1: a real limit without a usable reset time must not fail a healthy job.
func TestRealLimitWithoutUsableResetSurvives(t *testing.T) {
	for name, stated := range map[string]time.Duration{"missing": 0, "past": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			e, ran := realLimit(t, 6*time.Hour, stated, 0)
			if j := e.job("a"); j.State == job.Failed || ran.IsZero() {
				t.Fatalf("%s %q, ran again at %v", j.State, j.Reason, ran)
			}
		})
	}
}

// The default horizon is a claim: a limit that really lasts 6 h does not fail the
// job, and the job is not resumed before the claim ends while the picker does not
// contradict the limit.
func TestDefaultHorizonParksTheJob(t *testing.T) {
	e, ran := realLimit(t, 6*time.Hour, 0, 0)
	if ran.IsZero() {
		t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
	}
	if n := e.rt.count("start"); n > 4 {
		t.Fatalf("%d starts in 6 h of limit", n)
	}
}

// A reset in the past is a short claim: a limit that clears right after its
// stated reset does not park the job for hours.
func TestPastResetIsAShortClaim(t *testing.T) {
	e, ran := realLimit(t, 20*time.Minute, -time.Minute, 0)
	if ran.IsZero() {
		t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
	}
	if d := ran.Sub(time.Unix(1_800_000_000, 0)); d > time.Hour {
		t.Fatalf("job ran again only after %s of a 20 min limit", d)
	}
}

// A job that forges output and a limit line without a reset time, over and over,
// still ends at the total cap.
func TestForgedLoopWithoutResetEndsAtTheCap(t *testing.T) {
	e := newEnv(t)
	rt := &claimRuntime{clk: e.clk}
	e.sup = New(DefaultConfig(), e.store, e.clk, e.probe, rt, e.nt)
	e.submit(Spec{ID: "a", MaxRuntime: 100000 * time.Hour})
	o := e.obs("a")
	for range 200000 {
		if e.state("a") == job.Failed {
			break
		}
		if e.state("a") == job.Running {
			o.LimitHit, o.ResetAt = true, time.Time{}
			o.LastProgress = e.clk.Now().Add(time.Second)
		}
		e.step(5 * time.Minute)
	}
	j := e.job("a")
	if j.State != job.Failed || !strings.Contains(j.Reason, "100 times since it was queued") {
		t.Fatalf("%s %q", j.State, j.Reason)
	}
}

// A usage reading that contradicts the limit releases a default-horizon claim
// before its end.
func TestContradictionReleasesADefaultClaim(t *testing.T) {
	e, ran := realLimit(t, 30*time.Minute, 0, 20*time.Minute)
	if ran.IsZero() {
		t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
	}
	if d := ran.Sub(time.Unix(1_800_000_000, 0)); d > time.Hour {
		t.Fatalf("released only after %s, claim lasts %s", d, DefaultLimitHorizon)
	}
}
