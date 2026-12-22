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
	for e.clk.Now().Before(end.Add(AssumedLimitMax+time.Hour)) && e.state("a") != job.Failed {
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

// The assumed wait grows: a limit that really lasts 6 h costs a few launches, not
// one every probe, and does not use up the 8 in a row.
func TestAssumedWaitGrows(t *testing.T) {
	e, ran := realLimit(t, 6*time.Hour, 0, 0)
	if ran.IsZero() {
		t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
	}
	if n := e.rt.count("start"); n > 7 {
		t.Fatalf("%d starts in 6 h of limit", n)
	}
}

// A 429 or rate limit has no reset time and clears in minutes: the job is back
// within about 15 minutes, whether the reset is missing or already past.
func TestShortLimitWithoutResetResumesSoon(t *testing.T) {
	for name, stated := range map[string]time.Duration{"missing": 0, "past": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			e, ran := realLimit(t, 2*time.Minute, stated, 0)
			if ran.IsZero() {
				t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
			}
			if d := ran.Sub(time.Unix(1_800_000_000, 0)); d > 20*time.Minute {
				t.Fatalf("job ran again only after %s of a 2 min limit", d)
			}
		})
	}
}

func TestLimitResetAssumptions(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	stated := now.Add(3 * time.Hour)
	if r, assumed := limitReset(stated, now, 5); !r.Equal(stated) || assumed {
		t.Fatalf("stated reset: %s, %v", r, assumed)
	}
	var sum time.Duration
	for n, want := range []time.Duration{15, 30, 60, 120, 240, 300, 300, 300} {
		for _, in := range []time.Time{{}, now.Add(-time.Minute)} {
			r, assumed := limitReset(in, now, n+1)
			if !assumed || r.Sub(now) != want*time.Minute {
				t.Fatalf("n=%d: %s %v, want %s", n+1, r.Sub(now), assumed, want*time.Minute)
			}
		}
		if n < 7 {
			sum += want * time.Minute
		}
	}
	if sum < 17*time.Hour || sum > 18*time.Hour {
		t.Fatalf("waits before the 8th in a row add up to %s", sum)
	}
}

// The state reason says when the reset time is a guess.
func TestAssumedResetIsSaidInTheReason(t *testing.T) {
	for name, c := range map[string]struct {
		stated time.Duration
		want   string
	}{
		"missing": {0, "assumed limit end at"},
		"stated":  {3 * time.Hour, "waiting for limit reset at"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.submit(Spec{ID: "a"})
			o := e.obs("a")
			o.LimitHit = true
			if c.stated != 0 {
				o.ResetAt = e.clk.Now().Add(c.stated)
			}
			e.step(30 * time.Second)
			e.step(30 * time.Second)
			if j := e.job("a"); j.State != job.WaitingReset || !strings.Contains(j.Reason, c.want) {
				t.Fatalf("%s %q, want %q", j.State, j.Reason, c.want)
			}
		})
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

// A usage reading that contradicts the limit releases an assumed claim before
// its end: without the reading the third claim would run to about 111 minutes.
func TestContradictionReleasesAnAssumedClaim(t *testing.T) {
	e, ran := realLimit(t, 70*time.Minute, 0, 60*time.Minute)
	if ran.IsZero() {
		t.Fatalf("never ran again: %s %q", e.state("a"), e.job("a").Reason)
	}
	if d := ran.Sub(time.Unix(1_800_000_000, 0)); d > 100*time.Minute {
		t.Fatalf("released only after %s", d)
	}
}
