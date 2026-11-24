package claude

import (
	"os"
	"strings"
	"testing"
	"time"
)

var limitNow = time.Date(2026, 11, 24, 10, 12, 0, 0, time.UTC)

func TestParseLimitEvent(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ev, ok := ParseLimitEvent(read("limit_resets.jsonl"), limitNow)
	if !ok || ev.RateLimitType != "five_hour" || !ev.ResetsAt.Equal(time.Unix(1795600000, 0)) ||
		!ev.At.Equal(time.Date(2026, 11, 24, 10, 10, 0, 0, time.UTC)) {
		t.Fatalf("limit_resets: %+v %v", ev, ok)
	}
	ev, ok = ParseLimitEvent(read("sub_limit.jsonl"), time.Date(2026, 11, 24, 10, 31, 0, 0, time.UTC))
	if !ok || ev.RateLimitType != "" || ev.ResetsAt.Unix() != 1795600000 {
		t.Fatalf("sub_limit: %+v %v", ev, ok)
	}
	ev, ok = ParseLimitEvent([]byte(valid(`"rateLimitType":"seven_day_opus",`, `"type":"assistant"`, `"timestamp":"2026-11-24T10:10:00Z"`)), limitNow)
	if !ok || ev.RateLimitType != "seven_day_opus" {
		t.Fatalf("top-level type: %+v %v", ev, ok)
	}
}

// valid builds a limit entry; extra goes first, later args replace the
// type/timestamp fields.
func valid(extra, typ, ts string) string {
	return `{` + extra + typ + `,` + ts + `,"isApiErrorMessage":true,"error":"rate_limit","quotaLimits":{"resetsAt":1795600000},"message":{"model":"<synthetic>"}}`
}

func TestParseLimitEventRejects(t *testing.T) {
	good := valid("", `"type":"assistant"`, `"timestamp":"2026-11-24T10:10:00Z"`)
	if _, ok := ParseLimitEvent([]byte(good), limitNow); !ok {
		t.Fatal("baseline line must parse")
	}
	for name, line := range map[string]string{
		"not json":      `{`,
		"not api error": `{"type":"assistant","timestamp":"2026-11-24T10:10:00Z","error":"rate_limit","quotaLimits":{"resetsAt":1795600000}}`,
		"other error":   strings.Replace(good, `"rate_limit"`, `"overloaded"`, 1),
		"no quota":      `{"type":"assistant","timestamp":"2026-11-24T10:10:00Z","isApiErrorMessage":true,"error":"rate_limit"}`,
		"no resetsAt":   strings.Replace(good, `"resetsAt":1795600000`, `"x":1`, 1),
		"zero resetsAt": strings.Replace(good, `1795600000`, `0`, 1),
		"huge resetsAt": strings.Replace(good, `1795600000`, `1e30`, 1),
		"text only":     `{"type":"assistant","timestamp":"2026-11-24T10:10:00Z","isApiErrorMessage":true,"error":"rate_limit","message":{"content":[{"type":"text","text":"You've hit your limit · resets 6am (UTC)"}]}}`,
		"user entry":    strings.Replace(good, `"assistant"`, `"user"`, 1),
		"no type":       strings.Replace(good, `"type":"assistant",`, ``, 1),
		"sidechain":     strings.Replace(good, `"type":"assistant"`, `"type":"assistant","isSidechain":true`, 1),
		"real model":    strings.Replace(good, `<synthetic>`, `claude-opus-5-5`, 1),
		"no timestamp":  strings.Replace(good, `,"timestamp":"2026-11-24T10:10:00Z"`, ``, 1),
		"bad timestamp": strings.Replace(good, `2026-11-24T10:10:00Z`, `yesterday`, 1),
		"old":           strings.Replace(good, `10:10:00Z`, `09:01:00Z`, 1),
		"future":        strings.Replace(good, `10:10:00Z`, `10:23:00Z`, 1),
	} {
		if ev, ok := ParseLimitEvent([]byte(line), limitNow); ok {
			t.Errorf("%s: accepted %+v", name, ev)
		}
	}
	// no model at all is fine (the field is "when present")
	if _, ok := ParseLimitEvent([]byte(strings.Replace(good, `,"message":{"model":"<synthetic>"}`, ``, 1)), limitNow); !ok {
		t.Error("entry without message must parse")
	}
}
