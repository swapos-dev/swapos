package compact

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

// optionsFor returns the options of a golden case: files named cap-* run with
// a small line cap, everything else without one.
func optionsFor(name string) Options {
	if strings.HasPrefix(name, "cap-") {
		return Options{MaxLines: 50, KeepHead: 5, KeepTail: 8}
	}
	return Options{}
}

func cases(t testing.TB) []string {
	t.Helper()
	files, err := filepath.Glob("testdata/*.in")
	if err != nil || len(files) < 10 {
		t.Fatalf("need at least 10 golden cases, found %d (%v)", len(files), err)
	}
	return files
}

func readCase(t testing.TB, path string) (name, in string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(filepath.Base(path), ".in"), string(b)
}

func TestGolden(t *testing.T) {
	var origTotal, outTotal int
	for _, path := range cases(t) {
		name, in := readCase(t, path)
		t.Run(name, func(t *testing.T) {
			res := Compact(in, Default(), optionsFor(name))
			origTotal += res.OrigBytes
			outTotal += res.OutBytes
			golden := "testdata/" + name + ".golden"
			if *update {
				if err := os.WriteFile(golden, []byte(res.Text), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run go test -update)", err)
			}
			if res.Text != string(want) {
				t.Errorf("output differs from %s\n--- got ---\n%s\n--- want ---\n%s", golden, res.Text, want)
			}
		})
	}
	t.Logf("testdata total: %d -> %d bytes (%.1f%% smaller)", origTotal, outTotal,
		100*float64(origTotal-outTotal)/float64(max(origTotal, 1)))
}

func TestIdempotent(t *testing.T) {
	for _, path := range cases(t) {
		name, in := readCase(t, path)
		opt := optionsFor(name)
		once := Compact(in, Default(), opt)
		twice := Compact(once.Text, Default(), opt)
		if once.Text != twice.Text {
			t.Errorf("%s: not idempotent\n--- once ---\n%s\n--- twice ---\n%s", name, once.Text, twice.Text)
		}
	}
}

// signalsPresent returns the signal lines of in that are missing from out.
func signalsMissing(in, out string) []string {
	have := make(map[string]struct{})
	for _, l := range strings.Split(out, "\n") {
		have[sigKey(l)] = struct{}{}
	}
	var missing []string
	for _, l := range strings.Split(in, "\n") {
		if IsSignal(l) {
			if _, ok := have[sigKey(l)]; !ok {
				missing = append(missing, l)
			}
		}
	}
	return missing
}

func TestSignalsKept(t *testing.T) {
	for _, path := range cases(t) {
		name, in := readCase(t, path)
		res := Compact(in, Default(), optionsFor(name))
		if m := signalsMissing(in, res.Text); len(m) > 0 {
			t.Errorf("%s: signal lines dropped: %q", name, m)
		}
	}
}

// lcg is a tiny deterministic generator so the mixed-input test is reproducible.
type lcg uint64

func (g *lcg) next(n int) int {
	*g = *g*6364136223846793005 + 1442695040888963407
	return int((uint64(*g) >> 33) % uint64(n))
}

// TestMixedInputs builds inputs from random runs of lines taken from all the
// golden cases and checks signals and idempotence on each.
func TestMixedInputs(t *testing.T) {
	var pool [][]string
	for _, path := range cases(t) {
		_, in := readCase(t, path)
		if l, _ := splitLines(in); len(l) > 0 {
			pool = append(pool, l)
		}
	}
	g := lcg(42)
	for iter := 0; iter < 200; iter++ {
		var parts []string
		for k := 0; k < 1+g.next(6); k++ {
			src := pool[g.next(len(pool))]
			from := g.next(len(src))
			to := from + g.next(len(src)-from+1)
			parts = append(parts, src[from:to]...)
			if g.next(3) == 0 { // duplicate the chunk to provoke repeats
				parts = append(parts, src[from:to]...)
			}
		}
		in := strings.Join(parts, "\n") + "\n"
		for _, opt := range []Options{{}, {MaxLines: 40, KeepHead: 5, KeepTail: 8}} {
			once := Compact(in, Default(), opt)
			if m := signalsMissing(in, once.Text); len(m) > 0 {
				t.Fatalf("iter %d: signal lines dropped: %q\ninput:\n%s", iter, m, in)
			}
			if twice := Compact(once.Text, Default(), opt); twice.Text != once.Text {
				t.Fatalf("iter %d opt %+v: not idempotent\ninput:\n%s\nonce:\n%s\ntwice:\n%s", iter, opt, in, once.Text, twice.Text)
			}
		}
	}
}

type dropSignals struct{}

func (dropSignals) Name() string { return "drop-signals" }
func (dropSignals) Apply(lines []string) []string {
	var out []string
	for _, l := range lines {
		if !IsSignal(l) {
			out = append(out, l)
		}
	}
	return out
}

type upperCase struct{}

func (upperCase) Name() string { return "upper" }
func (upperCase) Apply(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.ToUpper(l)
	}
	return out
}

func TestGuardDiscardsBadRule(t *testing.T) {
	in := "start\nERROR: disk full\nmiddle\nmain.go:3:4: undefined: x\nend\n"
	res := Compact(in, []Rule{dropSignals{}}, Options{})
	if res.Text != in || len(res.Applied) != 0 {
		t.Fatalf("bad rule must be discarded and not recorded: %q %v", res.Text, res.Applied)
	}
	// A rule that changes a signal line (even without dropping a line) is also bad.
	res = Compact(in, []Rule{upperCase{}}, Options{})
	if res.Text != in || len(res.Applied) != 0 {
		t.Fatalf("rewriting rule must be discarded: %q %v", res.Text, res.Applied)
	}
	// Later good rules still run after a bad one.
	res = Compact("a  \nERROR x\n", []Rule{dropSignals{}, trailingSpaceRule{}}, Options{})
	if res.Text != "a\nERROR x\n" || len(res.Applied) != 1 || res.Applied[0] != "trailing-space" {
		t.Fatalf("unexpected result: %q %v", res.Text, res.Applied)
	}
}

func TestIsSignal(t *testing.T) {
	yes := []string{
		"ERROR: boom", "an Error occurred", "build FAILED", "Failure in step", "panic: nil", "FATAL: x",
		"NullPointerException at x", "Traceback (most recent call last):", "assertion x", "Segmentation fault (core dumped)",
		"--- FAIL: TestX (0.00s)", "FAIL\texample.org/p\t0.1s", "exit status 1", "process exited with code 137",
		"exit code: 2", "E   assert 1 == 2", "main.go:12:3: undefined: x", "  src/lib.rs:4:5: note", "returned a non-zero code: 1",
	}
	no := []string{
		"", "ok  \texample.org/p\t0.1s", "--- PASS: TestX (0.00s)", "exit status 0", "exit code 0",
		"Downloading react 12%", "E  two spaces", "12:30:45 started", "tests/a.py::t PASSED",
	}
	for _, l := range yes {
		if !IsSignal(l) {
			t.Errorf("IsSignal(%q) = false, want true", l)
		}
	}
	for _, l := range no {
		if IsSignal(l) {
			t.Errorf("IsSignal(%q) = true, want false", l)
		}
	}
}

func TestRules(t *testing.T) {
	tests := []struct {
		name, rule, in, want string
	}{
		{"ansi csi", "ansi", "\x1b[31mred\x1b[0m ok", "red ok"},
		{"ansi osc bel", "ansi", "\x1b]0;title\x07text", "text"},
		{"ansi osc st", "ansi", "\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\", "link"},
		{"ansi cr progress", "ansi", "10%\r50%\r100%", "100%"},
		{"ansi crlf", "ansi", "line\r", "line"},
		{"trailing blank runs", "trailing-space", "a  \n\n\n\n\nb\n\n\nc\n\nd", "a\n\nb\n\n\nc\n\nd"},
		{"repeat", "repeat", "x\nx\nx\nx\ny\ny", "x\n… (repeated 3 more times)\ny\ny"},
		{"near repeat", "near-repeat",
			"get 1 10%\nget 2 20%\nget 3 30%\nget 4 40%\nget 5 50%\ndone",
			"get 1 10%\n… (3 similar lines)\nget 5 50%\ndone"},
		{"near repeat keeps 4", "near-repeat", "a 1\na 2\na 3\na 4\nb", "a 1\na 2\na 3\na 4\nb"},
		{"near repeat uuid", "near-repeat",
			strings.Join([]string{
				"id 123e4567-e89b-12d3-a456-426614174000 at 2026-01-01T10:00:00Z",
				"id 223e4567-e89b-12d3-a456-426614174001 at 2026-01-01T10:00:01Z",
				"id 323e4567-e89b-12d3-a456-426614174002 at 2026-01-01T10:00:02Z",
				"id 423e4567-e89b-12d3-a456-426614174003 at 2026-01-01T10:00:03Z",
				"id 523e4567-e89b-12d3-a456-426614174004 at 2026-01-01T10:00:04Z",
			}, "\n"),
			"id 123e4567-e89b-12d3-a456-426614174000 at 2026-01-01T10:00:00Z\n… (3 similar lines)\nid 523e4567-e89b-12d3-a456-426614174004 at 2026-01-01T10:00:04Z"},
		{"near repeat spares signals", "near-repeat", "e 1\ne 2\nerror 3\ne 4\ne 5", "e 1\ne 2\nerror 3\ne 4\ne 5"},
		{"passing", "passing-tests", "ok  \ta\nok  \tb\nok  \tc\nFAIL\td", "… (3 passing test lines)\nFAIL\td"},
		{"passing keeps two", "passing-tests", "✓ a\n✓ b\nx", "✓ a\n✓ b\nx"},
		{"passing keeps failing run line", "passing-tests",
			"=== RUN   TestA\n=== RUN   TestB\n=== RUN   TestC\n--- FAIL: TestB (0s)",
			"=== RUN   TestA\n=== RUN   TestB\n=== RUN   TestC\n--- FAIL: TestB (0s)"},
		{"stack at frames", "stacktrace-dedupe",
			"E: x\n  at a (f.js:1)\n  at b (f.js:2)\n  at c (f.js:3)\nE: y\n  at a (f.js:1)\n  at b (f.js:2)\n  at c (f.js:3)",
			"E: x\n  at a (f.js:1)\n  at b (f.js:2)\n  at c (f.js:3)\nE: y\n… (same stack trace as above, 3 lines)"},
	}
	byName := map[string]Rule{}
	for _, r := range Default() {
		byName[r.Name()] = r
	}
	for _, tc := range tests {
		got := strings.Join(byName[tc.rule].Apply(strings.Split(tc.in, "\n")), "\n")
		if got != tc.want {
			t.Errorf("%s: got\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
}

func TestDefaultOrder(t *testing.T) {
	var names []string
	for _, r := range Default() {
		names = append(names, r.Name())
	}
	want := "ansi,trailing-space,repeat,near-repeat,stacktrace-dedupe,passing-tests"
	if strings.Join(names, ",") != want {
		t.Fatalf("rules = %v", names)
	}
}

func TestCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "line %c%d\n", 'a'+rune(i%7), i%5)
	}
	in := b.String()
	opt := Options{MaxLines: 30, KeepHead: 4, KeepTail: 6}
	res := Compact(in, nil, opt)
	if res.OutLines >= 30 || !strings.Contains(res.Text, "lines omitted)") {
		t.Fatalf("cap did not trigger: %d lines", res.OutLines)
	}
	// With a signal in the middle: kept with one line of context.
	lines := strings.Split(strings.TrimSuffix(in, "\n"), "\n")
	lines[150] = "panic: middle"
	in2 := strings.Join(lines, "\n") + "\n"
	res = Compact(in2, nil, opt)
	if !strings.Contains(res.Text, "line "+string(rune('a'+149%7))+fmt.Sprint(149%5)+"\npanic: middle\n") {
		t.Fatalf("signal or its context missing:\n%s", res.Text)
	}
	if res.Applied[len(res.Applied)-1] != "cap" {
		t.Fatalf("applied = %v", res.Applied)
	}
	// Defaults are used for zero head/tail; no cap when it already fits.
	if r := Compact("a\nb\nc\n", nil, Options{MaxLines: 10}); r.Text != "a\nb\nc\n" {
		t.Fatalf("unexpected cap: %q", r.Text)
	}
}

func TestResultCounts(t *testing.T) {
	in := strings.Repeat("same\n", 10)
	res := Compact(in, Default(), Options{})
	if res.OrigLines != 10 || res.OutLines != 2 || res.OrigBytes != len(in) || res.OutBytes != len(res.Text) {
		t.Fatalf("%+v", res)
	}
	if len(res.Applied) != 1 || res.Applied[0] != "repeat" {
		t.Fatalf("applied = %v", res.Applied)
	}
	if r := Compact("", Default(), Options{}); r.Text != "" || r.OrigLines != 0 || r.OutLines != 0 {
		t.Fatalf("%+v", r)
	}
}

// synthetic builds a log of about size bytes mixing progress noise, repeats,
// passing tests, an occasional error and repeated stack traces.
func synthetic(size int) string {
	var b strings.Builder
	b.Grow(size + 1024)
	for i := 0; b.Len() < size; i++ {
		switch i % 10 {
		case 0, 1, 2:
			fmt.Fprintf(&b, "2026-11-24T10:%02d:%02dZ INFO request %d served in %dms from node-%d\n", i/60%60, i%60, i, i%97, i%250)
		case 3:
			fmt.Fprintf(&b, "\x1b[32mDownloading\x1b[0m layer %d %d%%\r\x1b[2KDownloading layer %d done\n", i%9, i%100, i%9)
		case 4:
			b.WriteString("heartbeat ok   \n")
		case 5:
			fmt.Fprintf(&b, "=== RUN   TestCase%d\n--- PASS: TestCase%d (0.00s)\n", i, i)
		case 6:
			if i%1000 == 6 {
				fmt.Fprintf(&b, "ERROR: request %d failed: timeout\n", i)
			} else {
				b.WriteString("cache hit\n")
			}
		case 7:
			if i%500 == 7 {
				b.WriteString("goroutine 5 [running]:\nmain.work(0xc000010000)\n\t/src/main.go:10 +0x1f\nmain.main()\n\t/src/main.go:20 +0x2f\n\n")
			}
		default:
			fmt.Fprintf(&b, "worker %d processed batch %d\n", i%16, i)
		}
	}
	return b.String()
}

func BenchmarkCompact5MB(b *testing.B) {
	in := synthetic(5 << 20)
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	b.ResetTimer()
	var res Result
	for i := 0; i < b.N; i++ {
		res = Compact(in, Default(), Options{MaxLines: 2000})
	}
	b.ReportMetric(float64(res.OutBytes)/float64(res.OrigBytes)*100, "%out")
}

func TestSyntheticSignals(t *testing.T) {
	in := synthetic(1 << 20)
	res := Compact(in, Default(), Options{})
	if m := signalsMissing(in, res.Text); len(m) > 0 {
		t.Fatalf("signal lines dropped: %q", m[:min(3, len(m))])
	}
	if res.OutBytes >= res.OrigBytes {
		t.Fatalf("no reduction: %d -> %d", res.OrigBytes, res.OutBytes)
	}
}
