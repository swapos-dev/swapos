package policy

import (
	"regexp"
	"strings"
)

// compileGlob turns a glob into an anchored RE2 expression. Supported syntax:
// "*" (any run), "?" (one character) and, in path mode, "**" (any number of
// path segments). There are no character classes and no escapes; every other
// character is literal.
//
// Path mode ("/"-aware): "*" and "?" never cross a "/", "**/" matches zero or more
// directories, a trailing "/**" matches the directory itself and everything below
// it, and any other "**" matches any run including "/".
//
// Plain mode (tool names, commands, field values): "*" matches any run of
// characters, including spaces and "/".
func compileGlob(p string, pathMode bool) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s)^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case pathMode && c == '/' && p[i+1:] == "**":
			b.WriteString(`(?:/.*)?`)
			i += 2
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			j := i
			for j < len(p) && p[j] == '*' {
				j++
			}
			if pathMode && j < len(p) && p[j] == '/' && (i == 0 || p[i-1] == '/') {
				b.WriteString(`(?:.*/)?`)
				i = j // the loop's i++ skips the "/"
			} else {
				b.WriteString(`.*`)
				i = j - 1
			}
		case c == '*':
			if pathMode {
				b.WriteString(`[^/]*`)
			} else {
				b.WriteString(`.*`)
			}
		case c == '?':
			if pathMode {
				b.WriteString(`[^/]`)
			} else {
				b.WriteString(`.`)
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
