// Package compact shrinks tool output (test runs, logs, build output, diffs)
// deterministically and without ever removing an error or a failing test
// (ARCHITECTURE.md §7, "Deterministic compaction"). The caller is expected to
// keep the full original (the tool-output sandbox does), so compaction may drop
// noise but must keep every signal line, see IsSignal.
package compact

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Rule is one compaction step. Apply must not modify its argument and must be
// deterministic.
type Rule interface {
	Name() string
	Apply(lines []string) []string
}

// Options tune Compact.
type Options struct {
	// MaxLines caps the output length; 0 means no cap. Signal lines are never
	// dropped, so the output can still exceed the cap.
	MaxLines int
	// KeepHead and KeepTail are the lines kept at both ends when the cap
	// triggers. Zero (or negative) selects the defaults 40 and 80. If they do
	// not fit into MaxLines they are scaled to a third and two thirds of it.
	KeepHead, KeepTail int
}

// Result is the outcome of Compact.
type Result struct {
	Text      string
	OrigBytes int
	OutBytes  int
	OrigLines int
	OutLines  int
	// Applied lists the rules that changed something, in order, plus "cap"
	// if the line cap trimmed the output.
	Applied []string
}

const (
	defaultHead = 40
	defaultTail = 80
	capRuleName = "cap"
)

// Compact runs rules over input in order and then applies the optional cap.
//
// Guard: if a rule removes a signal line (compared after ANSI/CR cleanup and
// trailing-space trimming, so cosmetic changes are fine), the whole result of
// that rule is discarded and the rule is not recorded in Applied. Input that
// is valid JSON is returned unchanged.
func Compact(input string, rules []Rule, opt Options) Result {
	lines, trailingNL := splitLines(input)
	res := Result{OrigBytes: len(input), OrigLines: len(lines)}

	if isJSON(input) {
		res.Text, res.OutBytes, res.OutLines = input, len(input), len(lines)
		return res
	}

	for _, r := range rules {
		out := r.Apply(lines)
		if equalLines(lines, out) || !keepsSignals(lines, out) {
			continue
		}
		lines = out
		res.Applied = append(res.Applied, r.Name())
	}
	if capped := capLines(lines, opt); !equalLines(capped, lines) {
		lines = capped
		res.Applied = append(res.Applied, capRuleName)
	}

	res.Text = strings.Join(lines, "\n")
	if trailingNL && len(lines) > 0 {
		res.Text += "\n"
	}
	res.OutBytes, res.OutLines = len(res.Text), len(lines)
	return res
}

func splitLines(s string) (lines []string, trailingNL bool) {
	if s == "" {
		return nil, false
	}
	if strings.HasSuffix(s, "\n") {
		trailingNL = true
		s = s[:len(s)-1]
	}
	return strings.Split(s, "\n"), trailingNL
}

func isJSON(s string) bool {
	t := strings.TrimSpace(s)
	if len(t) < 2 {
		return false
	}
	if !(t[0] == '{' && t[len(t)-1] == '}') && !(t[0] == '[' && t[len(t)-1] == ']') {
		return false
	}
	return json.Valid([]byte(t))
}

func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sigKey is the identity of a signal line: the line after ANSI/CR cleanup and
// trailing-space trimming, i.e. what the cosmetic rules leave of it.
func sigKey(line string) string {
	return strings.TrimRight(cleanLine(line), " \t\r\v\f")
}

// keepsSignals reports whether every signal line of in is still present in out.
func keepsSignals(in, out []string) bool {
	// Fast path: rules keep line order, so walk both lists once and match each
	// input signal line with the next equal output line.
	j := 0
	fast := true
	for _, l := range in {
		if !IsSignal(l) {
			continue
		}
		key := sigKey(l)
		for j < len(out) && sigKey(out[j]) != key {
			j++
		}
		if j == len(out) {
			fast = false // a duplicate was folded into an earlier copy, or a line is gone
			break
		}
		j++
	}
	if fast {
		return true
	}
	// Slow path: set membership, independent of order and multiplicity.
	outKeys := make(map[string]struct{}, len(out))
	for _, o := range out {
		outKeys[sigKey(o)] = struct{}{}
	}
	for _, l := range in {
		if !IsSignal(l) {
			continue
		}
		if _, ok := outKeys[sigKey(l)]; !ok {
			return false
		}
	}
	return true
}

const markerPrefix = "… ("

// isMarker reports whether line is a placeholder written by a rule or the cap.
// Rules treat markers as barriers, which keeps a second pass from finding
// anything new (idempotence).
func isMarker(line string) bool {
	return strings.HasPrefix(line, markerPrefix) && strings.HasSuffix(line, ")")
}

func isOmitMarker(line string) bool {
	return isMarker(line) && strings.HasSuffix(line, " lines omitted)")
}

// omittedCount returns N for a "… (N lines omitted)" marker, else 1.
func omittedCount(line string) int {
	if !isOmitMarker(line) {
		return 1
	}
	var n int
	if _, err := fmt.Sscanf(line, "… (%d lines omitted)", &n); err == nil && n > 0 {
		return n
	}
	return 1
}

func capLines(lines []string, opt Options) []string {
	n := len(lines)
	if opt.MaxLines <= 0 || n <= opt.MaxLines {
		return lines
	}
	head, tail := opt.KeepHead, opt.KeepTail
	if head <= 0 {
		head = defaultHead
	}
	if tail <= 0 {
		tail = defaultTail
	}
	if head+tail > opt.MaxLines {
		head = opt.MaxLines / 3
		tail = opt.MaxLines - head
	}
	if head+tail >= n {
		return lines
	}
	mid := lines[head : n-tail]
	keep := make([]bool, len(mid))
	for i, l := range mid {
		if !IsSignal(l) {
			continue
		}
		keep[i] = true
		if i > 0 && !isOmitMarker(mid[i-1]) {
			keep[i-1] = true
		}
	}
	out := make([]string, 0, head+tail+16)
	out = append(out, lines[:head]...)
	omitted := 0
	flush := func() {
		if omitted > 0 {
			out = append(out, fmt.Sprintf("… (%d lines omitted)", omitted))
			omitted = 0
		}
	}
	for i, l := range mid {
		if keep[i] {
			flush()
			out = append(out, l)
		} else {
			omitted += omittedCount(l)
		}
	}
	flush()
	return append(out, lines[n-tail:]...)
}
