package compact

import "regexp"

// exitRe matches "exit status 1", "exit code: 2", "exited with code 137" on a
// lower-cased line; code 0 does not match.
var exitRe = regexp.MustCompile(`exit(?:ed)?(?: with)?(?: status| code)[ :=]*-?[1-9][0-9]*`)

// IsSignal reports whether line must never be dropped by compaction.
//
// A line is a signal when, ignoring case, it contains one of: error, fail
// (so also failed, failure, "--- FAIL", "FAIL\t"), panic, fatal, exception,
// traceback, assert, segfault, "segmentation fault", non-zero, warn (so also
// warning; the SWAPOS-44 gate showed the cap dropping a WARN that mattered); when it reports
// an exit status or exit code other than 0; when it starts with the pytest
// "E   " prefix; or when it begins with a compiler location "file.ext:LINE:COL:".
func IsSignal(line string) bool {
	if len(line) >= 4 && line[:4] == "E   " {
		return true
	}
	for i := 0; i < len(line); i++ {
		switch lower(line[i]) {
		case 'e':
			if foldPrefix(line[i:], "error") || foldPrefix(line[i:], "exception") {
				return true
			}
			if foldPrefix(line[i:], "exit") && exitSignal(line[i:]) {
				return true
			}
		case 'f':
			if foldPrefix(line[i:], "fail") || foldPrefix(line[i:], "fatal") {
				return true
			}
		case 'p':
			if foldPrefix(line[i:], "panic") {
				return true
			}
		case 't':
			if foldPrefix(line[i:], "traceback") {
				return true
			}
		case 'a':
			if foldPrefix(line[i:], "assert") {
				return true
			}
		case 's':
			if foldPrefix(line[i:], "segfault") || foldPrefix(line[i:], "segmentation fault") {
				return true
			}
		case 'n':
			if foldPrefix(line[i:], "non-zero") {
				return true
			}
		case 'w':
			if foldPrefix(line[i:], "warn") {
				return true
			}
		}
	}
	return hasLocation(line)
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// foldPrefix reports whether s starts with the lower-case ASCII string p,
// ignoring the case of s.
func foldPrefix(s, p string) bool {
	if len(s) < len(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		if lower(s[i]) != p[i] {
			return false
		}
	}
	return true
}

// exitSignal reports whether s (starting at "exit") reports a non-zero code.
func exitSignal(s string) bool {
	if len(s) > 64 {
		s = s[:64]
	}
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		b[i] = lower(s[i])
	}
	return exitRe.Match(b)
}

func isWordChar(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// hasLocation matches ^\s*PATH.ext:LINE:COL: where PATH.ext is made of word
// characters and . / \ + - and ext starts with a letter (compiler locations
// such as "main.go:12:3:").
func hasLocation(s string) bool {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	start := i
	for i < len(s) && (isWordChar(s[i]) || s[i] == '.' || s[i] == '/' || s[i] == '\\' || s[i] == '+' || s[i] == '-') {
		i++
	}
	if i == start || i >= len(s) || s[i] != ':' {
		return false
	}
	// the extension: after the last '.', a letter followed by word characters
	dot := -1
	for k := i - 1; k >= start; k-- {
		if s[k] == '.' {
			dot = k
			break
		}
		if !isWordChar(s[k]) {
			return false
		}
	}
	if dot < start+1 || dot+1 >= i || !(('a' <= lower(s[dot+1])) && lower(s[dot+1]) <= 'z') {
		return false
	}
	i++
	for n := 0; n < 2; n++ {
		d := i
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
		if i == d || i >= len(s) || s[i] != ':' {
			return false
		}
		i++
	}
	return true
}
