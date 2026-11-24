package claude

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// asst renders one assistant transcript line with usage.
func asst(ts, model string, side bool, in, cc, cr, out int64) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"isSidechain":%t,"message":{"role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		ts, side, model, in, cc, cr, out) + "\n"
}

func writeTranscript(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const userLine = `{"type":"user","timestamp":"2026-11-24T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"

func TestContextUsage(t *testing.T) {
	big := strings.Repeat("x", 4<<20+1000)
	filler := fmt.Sprintf(`{"type":"user","timestamp":"2026-11-24T10:00:00Z","message":{"role":"user","content":%q}}`, big) + "\n"

	cases := []struct {
		name    string
		content string
		windows map[string]int64
		want    Usage
	}{
		{"latest main-chain wins",
			asst("2026-11-24T10:00:01Z", "m1", false, 100, 200, 300, 400) +
				userLine +
				asst("2026-11-24T10:00:09Z", "m1", false, 1, 2, 3, 4),
			nil, Usage{Tokens: 10, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 9, 0, time.UTC)}},
		{"sidechain ignored",
			asst("2026-11-24T10:00:01Z", "m1", false, 50, 0, 0, 50) +
				asst("2026-11-24T10:00:09Z", "m1", true, 9000, 0, 0, 0),
			nil, Usage{Tokens: 100, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"synthetic ignored",
			asst("2026-11-24T10:00:01Z", "m1", false, 7, 0, 0, 0) +
				asst("2026-11-24T10:00:09Z", "<synthetic>", false, 99, 0, 0, 0),
			nil, Usage{Tokens: 7, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"1m window by suffix",
			asst("2026-11-24T10:00:01Z", "big-model[1m]", false, 500_000, 0, 0, 0),
			nil, Usage{Tokens: 500_000, Window: 1_000_000, Model: "big-model[1m]", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"override map beats suffix and default",
			asst("2026-11-24T10:00:01Z", "big-model[1m]", false, 5, 0, 0, 0),
			map[string]int64{"big-model[1m]": 300_000}, Usage{Tokens: 5, Window: 300_000, Model: "big-model[1m]", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"usage only near the start of a >4MiB file (fallback scan)",
			asst("2026-11-24T10:00:01Z", "m1", false, 1000, 0, 0, 0) + filler + filler,
			nil, Usage{Tokens: 1000, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"usage in the tail of a >4MiB file",
			filler + filler + asst("2026-11-24T10:00:01Z", "m1", false, 2000, 0, 0, 0),
			nil, Usage{Tokens: 2000, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
		{"no usage entries", userLine, nil, Usage{}},
		{"empty file", "", nil, Usage{}},
		{"torn last line", asst("2026-11-24T10:00:01Z", "m1", false, 3, 0, 0, 0) + `{"type":"assistant","message":{"usa`, nil,
			Usage{Tokens: 3, Window: 200_000, Model: "m1", At: time.Date(2026, 11, 24, 10, 0, 1, 0, time.UTC)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ContextUsage(writeTranscript(t, c.content), c.windows)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestContextUsageMissingFile(t *testing.T) {
	if _, err := ContextUsage(filepath.Join(t.TempDir(), "none.jsonl"), nil); !os.IsNotExist(err) {
		t.Fatalf("err = %v, want not-exist", err)
	}
}

func TestUsageRatio(t *testing.T) {
	if r := (Usage{Tokens: 150, Window: 200}).Ratio(); r != 0.75 {
		t.Fatalf("ratio = %v", r)
	}
	if (Usage{Tokens: 1}).Ratio() != 0 {
		t.Fatal("zero window must give ratio 0")
	}
}

func TestProbeFillsContext(t *testing.T) {
	p := writeTranscript(t, userLine+asst("2026-11-24T10:00:01Z", "m1", false, 120_000, 0, 0, 20_000))
	pr := NewProbe(ProbeConfig{
		Locate: func(*job.Job) (string, error) { return p, nil },
		Alive:  func(*job.Job) (bool, error) { return true, nil },
	})
	obs, err := pr.Observe(context.Background(), &job.Job{ID: "j"})
	if err != nil {
		t.Fatal(err)
	}
	if obs.ContextTokens != 140_000 || obs.ContextWindow != 200_000 {
		t.Fatalf("context = %d/%d", obs.ContextTokens, obs.ContextWindow)
	}
}
