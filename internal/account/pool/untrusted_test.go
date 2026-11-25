package pool

import (
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/job"
)

// A limit entry a job wrote into its own transcript (reset 30 days out) must not
// mark the account limited for other jobs: with a usage source it is held ten
// minutes, a usage poll is scheduled, and nothing else changes (ADR-0014 §5).
func TestForgedFarEventDoesNotLimitTheAccount(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.pool.spawn = func(f func()) { f() } // the scheduled poll runs at once
	forged := claude.LimitEvent{ResetsAt: t0.Add(30 * 24 * time.Hour), RateLimitType: "seven_day"}
	if err := r.pool.Limited("a", forged); err != nil {
		t.Fatal(err)
	}
	if r.src.reads != 1 {
		t.Fatalf("usage polls = %d, want the immediate one", r.src.reads)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(t0.Add(unconfirmedHold)) {
		t.Fatalf("LimitedUntil = %v, want only the unconfirmed hold", got)
	}
	r.clk.Advance(unconfirmedHold + time.Second)
	if got, _ := r.pool.Pick(bg, newJob("j", "", job.Queued)); got != "a" {
		t.Fatalf("Pick = %q: the forged event parked the account", got)
	}
}

// Even a confirmed event never holds longer than the 7-day horizon.
func TestConfirmedEventIsCappedAtSevenDays(t *testing.T) {
	r := newRig(t, twoAccounts)
	r.runNow()
	r.usage("a", 100, 100)
	if err := r.pool.Limited("a", claude.LimitEvent{ResetsAt: t0.Add(30 * 24 * time.Hour), RateLimitType: "five_hour"}); err != nil {
		t.Fatal(err)
	}
	if got := r.row("a").LimitedUntil; !got.Equal(t0.Add(maxLimitHorizon)) {
		t.Fatalf("LimitedUntil = %v, want t0+7d", got)
	}
}
