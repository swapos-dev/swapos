package compact

import (
	"fmt"
	"strings"
)

// ---- stacktrace-dedupe -----------------------------------------------------

type stackRule struct{}

func (stackRule) Name() string { return "stacktrace-dedupe" }

const stackMinLines = 3

// Apply keeps the first copy of a stack trace and replaces later identical
// copies with a marker. Recognised: Go goroutine blocks (addresses and
// goroutine numbers ignored when comparing, except on signal lines), Python
// "Traceback" blocks and runs of Java/JS "at ..." frames.
func (stackRule) Apply(lines []string) []string {
	if isDiff(lines) {
		return lines
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		end, key := stackBlockAt(lines, i)
		if end == 0 {
			out = append(out, lines[i])
			i++
			continue
		}
		if _, dup := seen[key]; dup {
			out = append(out, fmt.Sprintf("… (same stack trace as above, %d lines)", end-i))
		} else {
			seen[key] = struct{}{}
			out = append(out, lines[i:end]...)
		}
		i = end
	}
	return out
}

// stackBlockAt returns the exclusive end and the comparison key of a stack
// trace starting at lines[i], or end 0 if none starts there.
func stackBlockAt(lines []string, i int) (end int, key string) {
	l := lines[i]
	switch {
	case isGoroutineHeader(l):
		end = i + 1
		for end < len(lines) && lines[end] != "" {
			end++
		}
		if end-i < stackMinLines {
			return 0, ""
		}
		var b strings.Builder
		b.WriteString("go\n")
		b.WriteString(maskKey(l))
		for _, f := range lines[i+1 : end] {
			b.WriteByte('\n')
			switch {
			case IsSignal(f):
				b.WriteString(f) // exact: a differing signal line must stay visible
			case strings.HasPrefix(f, "created by "):
				b.WriteString(maskKey(f))
			default:
				b.WriteString(maskHex(f))
			}
		}
		return end, b.String()
	case strings.HasPrefix(l, "Traceback (most recent call last):"):
		end = i + 1
		for end < len(lines) && isIndented(lines[end]) {
			end++
		}
		if end < len(lines) && lines[end] != "" && !isIndented(lines[end]) &&
			!strings.HasPrefix(lines[end], "Traceback (most recent call last):") && !isMarker(lines[end]) {
			end++ // the exception line
		}
		if end-i < stackMinLines {
			return 0, ""
		}
		return end, "py\n" + strings.Join(lines[i:end], "\n")
	case isAtFrame(l):
		end = i + 1
		for end < len(lines) && isAtFrame(lines[end]) {
			end++
		}
		if end-i < stackMinLines {
			return 0, ""
		}
		return end, "at\n" + strings.Join(lines[i:end], "\n")
	}
	return 0, ""
}

func isIndented(l string) bool { return l != "" && (l[0] == ' ' || l[0] == '\t') }

func isAtFrame(l string) bool {
	if !isIndented(l) {
		return false
	}
	t := strings.TrimLeft(l, " \t")
	return strings.HasPrefix(t, "at ") && len(t) > 3
}

// isGoroutineHeader matches "goroutine 12 [running]:" and the like.
func isGoroutineHeader(l string) bool {
	rest, ok := strings.CutPrefix(l, "goroutine ")
	if !ok || !strings.HasSuffix(l, ":") {
		return false
	}
	i := 0
	for i < len(rest) && isDigitByte(rest[i]) {
		i++
	}
	return i > 0 && strings.HasPrefix(rest[i:], " [")
}

// maskHex replaces every 0x-prefixed hex number by "0x#".
func maskHex(s string) string {
	if !strings.Contains(s, "0x") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '0' && i+2 < len(s) && s[i+1] == 'x' && isHexByte(s[i+2]) {
			j := i + 2
			for j < len(s) && isHexByte(s[j]) {
				j++
			}
			b.WriteString("0x#")
			i = j
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// ---- passing-tests ---------------------------------------------------------

type passingRule struct{}

func (passingRule) Name() string { return "passing-tests" }

const passingMin = 3

// Apply collapses runs of 3 or more consecutive passing-test lines (go test
// "--- PASS", "=== RUN" and "ok  <pkg>", pytest "PASSED", jest "✓"). Lines that
// are signals, belong to a test that fails ("=== RUN" of a "--- FAIL" test), or
// sit between passing lines are kept verbatim, so a failing test and its output
// are never touched.
func (passingRule) Apply(lines []string) []string {
	if isDiff(lines) {
		return lines
	}
	failed := failedTests(lines)
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && isPassLine(lines[j], failed) {
			j++
		}
		if j-i >= passingMin {
			out = append(out, fmt.Sprintf("… (%d passing test lines)", j-i))
			i = j
			continue
		}
		if j == i {
			j = i + 1
		}
		out = append(out, lines[i:j]...)
		i = j
	}
	return out
}

func failedTests(lines []string) map[string]struct{} {
	failed := make(map[string]struct{})
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "--- FAIL:") {
			if f := strings.Fields(t); len(f) >= 3 {
				failed[f[2]] = struct{}{}
			}
		}
	}
	return failed
}

func isPassLine(l string, failed map[string]struct{}) bool {
	if isMarker(l) {
		return false
	}
	return looksPassing(l, failed) && !IsSignal(l)
}

// looksPassing is the cheap pattern check; the signal check comes after it so
// ordinary lines never pay for it.
func looksPassing(l string, failed map[string]struct{}) bool {
	t := strings.TrimSpace(l)
	switch {
	case strings.HasPrefix(t, "--- PASS"):
		return true
	case strings.HasPrefix(t, "=== RUN"):
		f := strings.Fields(t)
		if len(f) >= 3 {
			if _, bad := failed[f[2]]; bad {
				return false
			}
		}
		return true
	case len(l) > 2 && strings.HasPrefix(l, "ok") && (l[2] == ' ' || l[2] == '\t'):
		return true
	case strings.HasPrefix(t, "✓") || strings.HasPrefix(t, "√"):
		return true
	case strings.Contains(t, "::"):
		for _, f := range strings.Fields(t) {
			if f == "PASSED" {
				return true
			}
		}
	}
	return false
}
