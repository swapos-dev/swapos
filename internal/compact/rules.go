package compact

import (
	"fmt"
	"strings"
)

// Default returns the standard rule set, in application order.
func Default() []Rule {
	return []Rule{
		ansiRule{},
		trailingSpaceRule{},
		repeatRule{},
		nearRepeatRule{},
		stackRule{},
		passingRule{},
	}
}

// isDiff reports whether the lines look like a unified diff. Content rules
// leave diffs alone: repeated lines inside a hunk are real content.
func isDiff(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, "diff --git ") || (strings.HasPrefix(l, "@@ -") && strings.Contains(l, " @@")) {
			return true
		}
	}
	return false
}

// ---- ansi ------------------------------------------------------------------

type ansiRule struct{}

func (ansiRule) Name() string { return "ansi" }

func (ansiRule) Apply(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = cleanLine(l)
	}
	return out
}

// cleanLine removes ANSI/VT escape sequences (CSI, OSC, DCS-style strings and
// two-byte escapes) and keeps only the text after the last carriage return, so
// progress bars that overwrite themselves collapse to their final state. A
// single trailing CR (CRLF line ending) is ignored.
func cleanLine(s string) string {
	if !strings.ContainsAny(s, "\x1b\r") {
		return s
	}
	s = strings.TrimSuffix(s, "\r")
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		s = s[i+1:]
	}
	if strings.IndexByte(s, 0x1b) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c != 0x1b {
			b.WriteByte(c)
			i++
			continue
		}
		i++
		if i >= n {
			break
		}
		switch s[i] {
		case '[': // CSI: parameters/intermediates 0x20-0x3f, one final byte
			i++
			for i < n && s[i] >= 0x20 && s[i] <= 0x3f {
				i++
			}
			if i < n {
				i++
			}
		case ']', 'P', 'X', '^', '_': // OSC and other strings, end at BEL or ST
			i++
			for i < n {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default: // ESC, intermediates 0x20-0x2f, one final byte
			for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
				i++
			}
			if i < n {
				i++
			}
		}
	}
	return b.String()
}

// ---- trailing-space --------------------------------------------------------

type trailingSpaceRule struct{}

func (trailingSpaceRule) Name() string { return "trailing-space" }

func (trailingSpaceRule) Apply(lines []string) []string {
	out := make([]string, 0, len(lines))
	blanks := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t\r\v\f")
		if l == "" {
			blanks++
			// a run of 3 or more blank lines becomes one
			if blanks == 3 {
				out = out[:len(out)-2]
			} else if blanks > 3 {
				continue
			}
		} else {
			blanks = 0
		}
		out = append(out, l)
	}
	return out
}

// ---- repeat ----------------------------------------------------------------

type repeatRule struct{}

func (repeatRule) Name() string { return "repeat" }

// Apply collapses runs of 3 or more identical lines into the first line plus
// a marker. This is lossless, so it also applies to identical signal lines.
func (repeatRule) Apply(lines []string) []string {
	if isDiff(lines) {
		return lines
	}
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i + 1
		if !isMarker(lines[i]) {
			for j < len(lines) && lines[j] == lines[i] {
				j++
			}
		}
		if n := j - i; n >= 3 {
			out = append(out, lines[i], fmt.Sprintf("… (repeated %d more times)", n-1))
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	return out
}

// ---- near-repeat -----------------------------------------------------------

type nearRepeatRule struct{}

func (nearRepeatRule) Name() string { return "near-repeat" }

const nearRepeatMin = 5

// Apply collapses runs of 5 or more consecutive lines that are identical after
// masking numbers, hex values and UUIDs. The first and the last line are kept
// and the marker counts the lines in between. Signal lines never take part.
func (nearRepeatRule) Apply(lines []string) []string {
	if isDiff(lines) {
		return lines
	}
	eligible := func(l string) bool {
		return !isMarker(l) && strings.TrimSpace(l) != "" && !IsSignal(l)
	}
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if !eligible(lines[i]) {
			out = append(out, lines[i])
			i++
			continue
		}
		key := maskKey(lines[i])
		j := i + 1
		for j < len(lines) && eligible(lines[j]) {
			k := maskKey(lines[j])
			if k != key {
				break
			}
			j++
		}
		if j-i >= nearRepeatMin {
			out = append(out, lines[i], fmt.Sprintf("… (%d similar lines)", j-i-2), lines[j-1])
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	return out
}

func isWordByte(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

func isHexByte(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func isDigitByte(c byte) bool { return '0' <= c && c <= '9' }

func allBytes(s string, f func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !f(s[i]) {
			return false
		}
	}
	return true
}

// maskKey replaces numbers, 0x-hex, hex ids (4+ hex chars incl. a digit, which
// also covers UUID groups and short hashes) and any digit run by '#'.
func maskKey(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if !isWordByte(c) {
			b = append(b, c)
			i++
			continue
		}
		j := i
		for j < len(s) && isWordByte(s[j]) {
			j++
		}
		tok := s[i:j]
		i = j
		switch {
		case allBytes(tok, isDigitByte):
			b = append(b, '#')
		case len(tok) > 2 && (tok[:2] == "0x" || tok[:2] == "0X") && allBytes(tok[2:], isHexByte):
			b = append(b, '#')
		case len(tok) >= 4 && allBytes(tok, isHexByte) && !allBytes(tok, func(c byte) bool { return !isDigitByte(c) }):
			b = append(b, '#')
		default:
			prevDigit := false
			for k := 0; k < len(tok); k++ {
				if isDigitByte(tok[k]) {
					if !prevDigit {
						b = append(b, '#')
					}
					prevDigit = true
					continue
				}
				prevDigit = false
				b = append(b, tok[k])
			}
		}
	}
	return string(b)
}
