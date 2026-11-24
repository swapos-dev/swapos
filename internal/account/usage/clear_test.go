package usage

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/clock"
)

func TestBaseExcludesLimitEventsAndClearLimit(t *testing.T) {
	clk := clock.NewFake(time.Unix(1_800_000_000, 0).UTC())
	src := &fakeSource{name: "endpoint", clk: clk, steps: []step{ok(30)}}
	p := newPoller(clk, src)
	p.Add("a")
	if u := p.Base("a"); len(u.Windows) != 0 {
		t.Fatalf("Base before any poll = %+v", u)
	}
	p.Tick(context.Background())
	if err := p.Limit("a", claude.LimitEvent{ResetsAt: clk.Now().Add(time.Hour), RateLimitType: "unknown"}); err != nil {
		t.Fatal(err)
	}
	if u, _ := p.Get("a"); u.Windows["5h"].UsedPct != 100 {
		t.Fatalf("Get lacks the event: %+v", u)
	}
	if u := p.Base("a"); u.Windows["5h"].UsedPct != 30 || u.Source != "endpoint" {
		t.Fatalf("Base shows the event: %+v", u)
	}
	got := p.ClearLimit("a", "5h", "weekly:opus")
	if !reflect.DeepEqual(got, []string{"5h"}) {
		t.Fatalf("ClearLimit(5h, opus) = %v", got)
	}
	if u, _ := p.Get("a"); u.Windows["5h"].UsedPct != 30 || u.Windows["weekly"].UsedPct != 15 && u.Windows["weekly"].UsedPct != 100 {
		t.Fatalf("after clearing 5h: %+v", u)
	}
	got = p.ClearLimit("a") // everything left
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"weekly"}) {
		t.Fatalf("ClearLimit(all) = %v", got)
	}
	if u, _ := p.Get("a"); u.Windows["weekly"].UsedPct != 15 {
		t.Fatalf("after clearing all: %+v", u)
	}
	if p.ClearLimit("nope") != nil || p.Base("nope").Windows != nil {
		t.Fatal("unknown account")
	}
	if !p.HasSources() || (&Poller{}).HasSources() {
		t.Fatal("HasSources")
	}
	if !reflect.DeepEqual(LimitWindows("five_hour"), []string{"5h"}) {
		t.Fatal("LimitWindows")
	}
}
