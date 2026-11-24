package policy

import (
	"regexp"
	"strings"
)

// Best-effort shell tokenizer for Bash tool commands.
//
// parseCommand splits a command line into "simple commands" so that a rule written
// for `git push --force` also sees it inside `cd x && git push --force`,
// `FOO=1 /usr/bin/git push --force`, `sudo git push --force`, `echo $(git push -f)`,
// `bash -c 'git push -f'` and so on. It is NOT a shell: it does not expand variables,
// globs, aliases or functions, and it cannot see into scripts, `find -exec`,
// ANSI-C quoting ($'..') or anything that builds a command at run time.
// See docs/policies.md.
//
// What it does handle:
//   - separators: ; && || | |& & and newlines (outside quotes);
//   - single quotes, double quotes, backslash escapes, comments;
//   - $( ... ) and `...` (also inside double quotes), <( ... ) and >( ... ),
//     each parsed recursively as further commands;
//   - leading VAR=value assignments, reserved words (if/then/do/!/...),
//     wrappers (sudo, doas, env, command, exec, nohup, time, nice, timeout, xargs, ...);
//   - the directory part of the binary (/usr/bin/git -> git);
//   - git global options before the subcommand (git -C dir -c k=v push ...);
//   - sh/bash/zsh/dash/ksh/ash -c '<string>' and eval <args>, parsed recursively.
//
// `complex` is set when the command uses syntax we do not fully model
// (redirections, subshells, background jobs, heredocs, compound commands,
// unbalanced quotes). Allow rules never match a complex command.

const maxDepth = 8

type simple struct {
	text  string // normalized: unquoted words joined by single spaces, wrappers etc. removed
	raw   string // unquoted words as written, before normalization
	norm  bool   // normalization removed something; allow rules never match such a segment
	chain int    // commands joined by a pipe share a chain id
}

type parsed struct {
	simples   []simple
	complex   bool
	nextChain int
}

func parseCommand(cmd string) *parsed {
	p := &parsed{}
	p.scan(cmd, 0)
	return p
}

func (p *parsed) newChain() int { p.nextChain++; return p.nextChain }

// chains returns, for every pipeline of two or more commands, the segments
// joined with " | ".
func (p *parsed) chains() []string {
	var order []int
	groups := map[int][]string{}
	for _, s := range p.simples {
		if _, ok := groups[s.chain]; !ok {
			order = append(order, s.chain)
		}
		groups[s.chain] = append(groups[s.chain], s.text)
	}
	var out []string
	for _, id := range order {
		if g := groups[id]; len(g) > 1 {
			out = append(out, strings.Join(g, " | "))
		}
	}
	return out
}

func (p *parsed) scan(s string, depth int) {
	if depth > maxDepth {
		// Too deep to parse: keep the remaining text as a candidate so deny and ask
		// rules still see it, and make allow rules refuse the line.
		p.complex = true
		if t := collapse(s); t != "" {
			p.simples = append(p.simples, simple{text: t, raw: t, norm: true, chain: p.newChain()})
		}
		return
	}
	chain := p.newChain()
	var words []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	end := func(pipe bool) {
		flush()
		if len(words) > 0 {
			p.emit(words, chain, depth)
			words = nil
		}
		if !pipe {
			chain = p.newChain()
		}
	}
	sub := func(inner string, ok bool) {
		if !ok {
			p.complex = true
		}
		p.scan(inner, depth+1)
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\r':
			flush()
		case '\n', ';':
			end(false)
		case '|':
			switch {
			case i+1 < len(s) && s[i+1] == '|':
				i++
				end(false)
			case i+1 < len(s) && s[i+1] == '&':
				i++
				end(true)
			default:
				end(true)
			}
		case '&':
			switch {
			case i+1 < len(s) && s[i+1] == '&':
				i++
				end(false)
			case inWord && i > 0 && (s[i-1] == '>' || s[i-1] == '<'): // 2>&1
				cur.WriteByte(c)
			case i+1 < len(s) && s[i+1] == '>': // &>file
				p.complex = true
				cur.WriteByte(c)
				inWord = true
			default: // background job
				p.complex = true
				end(false)
			}
		case '<', '>':
			p.complex = true
			if i+1 < len(s) && s[i+1] == '(' { // process substitution
				inner, e, ok := matchParen(s, i+2)
				sub(inner, ok)
				i = e - 1
				continue
			}
			cur.WriteByte(c)
			inWord = true
		case '(', ')':
			p.complex = true
			end(false)
		case '$':
			if i+1 < len(s) && s[i+1] == '(' {
				inner, e, ok := matchParen(s, i+2)
				sub(inner, ok)
				cur.WriteString(s[i:e])
				inWord = true
				i = e - 1
				continue
			}
			if i+1 < len(s) && s[i+1] == '\'' {
				p.complex = true // ANSI-C quoting: contents are not decoded
			}
			cur.WriteByte(c)
			inWord = true
		case '`':
			inner, e, ok := backtick(s, i+1)
			sub(inner, ok)
			cur.WriteString(s[i:e])
			inWord = true
			i = e - 1
		case '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				p.complex = true
				cur.WriteString(s[i+1:])
				i = len(s)
			} else {
				cur.WriteString(s[i+1 : i+1+j])
				i += j + 1
			}
			inWord = true
		case '"':
			j := i + 1
			closed := false
			for ; j < len(s); j++ {
				d := s[j]
				if d == '"' {
					closed = true
					break
				}
				switch {
				case d == '\\' && j+1 < len(s):
					n := s[j+1]
					switch n {
					case '$', '"', '\\', '`':
						cur.WriteByte(n)
						j++
					case '\n':
						j++
					default:
						cur.WriteByte(d)
					}
				case d == '$' && j+1 < len(s) && s[j+1] == '(':
					inner, e, ok := matchParen(s, j+2)
					sub(inner, ok)
					cur.WriteString(s[j:e])
					j = e - 1
				case d == '`':
					inner, e, ok := backtick(s, j+1)
					sub(inner, ok)
					cur.WriteString(s[j:e])
					j = e - 1
				default:
					cur.WriteByte(d)
				}
			}
			if !closed {
				p.complex = true
			}
			inWord = true
			i = j
		case '\\':
			switch {
			case i+1 >= len(s):
				p.complex = true
			case s[i+1] == '\n':
				i++
			default:
				cur.WriteByte(s[i+1])
				inWord = true
				i++
			}
		case '#':
			if !inWord {
				for i+1 < len(s) && s[i+1] != '\n' {
					i++
				}
				continue
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	end(false)
}

// matchParen returns the text between an already-consumed "(" and its matching ")",
// and the index just after that ")". ok is false if there is no closing paren
// (inner is then the rest of the string).
func matchParen(s string, start int) (inner string, end int, ok bool) {
	depth := 1
	for k := start; k < len(s); k++ {
		switch s[k] {
		case '\\':
			k++
		case '\'':
			if j := strings.IndexByte(s[k+1:], '\''); j >= 0 {
				k += j + 1
			}
		case '"':
			for k++; k < len(s) && s[k] != '"'; k++ {
				if s[k] == '\\' {
					k++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start:k], k + 1, true
			}
		}
	}
	return s[start:], len(s), false
}

// backtick returns the text of a `...` substitution whose opening backtick is just
// before start, and the index just after the closing backtick.
func backtick(s string, start int) (inner string, end int, ok bool) {
	for k := start; k < len(s); k++ {
		switch s[k] {
		case '\\':
			k++
		case '`':
			return strings.ReplaceAll(s[start:k], "\\`", "`"), k + 1, true
		}
	}
	return s[start:], len(s), false
}

var assignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)

var reserved = map[string]bool{
	"!": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true,
	"fi": true, "while": true, "until": true, "do": true, "done": true, "for": true,
	"case": true, "esac": true, "select": true, "function": true,
}

type wrapper struct {
	argFlags   map[string]bool // flags that consume the next word
	boolFlags  map[string]bool // flags known to take no value; any other flag makes the line complex
	positional int             // positional words to skip after the flags
}

func flagSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

var wrappers = map[string]wrapper{
	"sudo": {argFlags: flagSet("-u", "-g", "-h", "-p", "-C", "-r", "-t", "-U", "-D", "-R", "-T",
		"--user", "--group", "--host", "--prompt", "--close-from", "--chdir", "--role", "--type", "--other-user"),
		boolFlags: flagSet("-A", "-b", "-E", "-H", "-k", "-K", "-n", "-P", "-S", "-s", "-i", "--preserve-env", "--login", "--shell", "--non-interactive", "--stdin", "--background", "--set-home")},
	"doas": {argFlags: flagSet("-u", "-C"), boolFlags: flagSet("-n", "-s")},
	// env -S / --split-string take a command string; emit handles them specially.
	"env":     {argFlags: flagSet("-u", "-C", "--unset", "--chdir"), boolFlags: flagSet("-i", "-0", "-v", "--ignore-environment", "--null", "--debug")},
	"command": {boolFlags: flagSet("-p")},
	"builtin": {},
	"exec":    {argFlags: flagSet("-a"), boolFlags: flagSet("-c", "-l")},
	"nohup":   {},
	"time":    {argFlags: flagSet("-f", "-o", "--format", "--output"), boolFlags: flagSet("-p", "-v", "-a", "--portability", "--verbose", "--append")},
	"setsid":  {boolFlags: flagSet("-c", "-f", "-w", "--ctty", "--fork", "--wait")},
	"nice":    {argFlags: flagSet("-n", "--adjustment")},
	"ionice":  {argFlags: flagSet("-c", "-n", "-p"), boolFlags: flagSet("-t")},
	"timeout": {argFlags: flagSet("-s", "-k", "--signal", "--kill-after"), boolFlags: flagSet("--foreground", "--preserve-status", "-v", "--verbose"), positional: 1},
	"stdbuf":  {argFlags: flagSet("-i", "-o", "-e")},
	"xargs": {argFlags: flagSet("-I", "-n", "-P", "-d", "-L", "-s", "-E", "-a", "-l", "-i"),
		boolFlags: flagSet("-0", "-r", "-t", "-x", "-p", "--null", "--no-run-if-empty", "--verbose")},
	"unbuffer": {},
	"chronic":  {},
}

var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}

var gitArgOpts = flagSet("-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--super-prefix", "--config-env")

func baseName(w string) string {
	if i := strings.LastIndexByte(w, '/'); i >= 0 && i+1 < len(w) {
		return w[i+1:]
	}
	return w
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// shellOptArgs are shell options whose next word is a value, not the -c string.
var shellOptArgs = flagSet("-o", "-O", "+o", "+O", "--rcfile", "--init-file")

// shellCommand finds the -c string of a shell invocation. found is false when the
// shell is not run with -c; ok is false when the invocation could not be understood.
func shellCommand(words []string) (cmd string, found, ok bool) {
	for i := 1; i < len(words); i++ {
		w := words[i]
		switch {
		case w == "--":
			return "", false, true
		case shellOptArgs[w]:
			i++
		case strings.HasPrefix(w, "--"):
			// other long options (--login, --norc, ...) take no value
		case strings.HasPrefix(w, "-") || strings.HasPrefix(w, "+"):
			if !strings.Contains(w, "c") {
				continue
			}
			if strings.ContainsAny(w, "oO") || i+1 >= len(words) {
				return "", true, false // value-taking option mixed with c
			}
			return words[i+1], true, true
		default:
			return "", false, true // a script file
		}
	}
	return "", false, true
}

// emit normalizes one command's words and records it. text is the normalized form;
// raw is the unquoted form as written. norm records that normalization removed
// something (assignment, wrapper, binary directory, git option), which allow rules
// must not look past.
func (p *parsed) emit(words []string, chain, depth int) {
	raw := collapse(strings.Join(words, " "))
	norm := false
	for len(words) > 0 {
		if assignRe.MatchString(words[0]) {
			words = words[1:]
			norm = true
			continue
		}
		if reserved[words[0]] {
			p.complex = true
			norm = true
			words = words[1:]
			continue
		}
		b := baseName(words[0])
		w, isWrapper := wrappers[b]
		if !isWrapper {
			break
		}
		norm = true
		words = words[1:]
		for len(words) > 0 && strings.HasPrefix(words[0], "-") && words[0] != "-" {
			f := words[0]
			words = words[1:]
			if f == "--" {
				break
			}
			if b == "env" {
				var arg string
				switch {
				case (f == "-S" || f == "--split-string") && len(words) > 0:
					arg, words = words[0], words[1:]
				case strings.HasPrefix(f, "--split-string="):
					arg = strings.TrimPrefix(f, "--split-string=")
				case strings.HasPrefix(f, "-S") && len(f) > 2:
					arg = f[2:]
				}
				if arg != "" || f == "-S" || f == "--split-string" {
					p.complex = true
					p.scan(arg, depth+1)
					continue
				}
			}
			switch {
			case w.argFlags[f]:
				if len(words) > 0 {
					words = words[1:]
				}
			case w.boolFlags[f]:
			default:
				p.complex = true // unknown flag: we may have mis-skipped a value
			}
		}
		for n := w.positional; n > 0 && len(words) > 0; n-- {
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return
	}
	if strings.Contains(words[0], "/") {
		norm = true
	}
	words = append([]string{baseName(words[0])}, words[1:]...)

	switch bin := words[0]; {
	case bin == "git":
		i := 1
		for i < len(words) && strings.HasPrefix(words[i], "-") {
			if gitArgOpts[words[i]] {
				i++
			}
			i++
		}
		if i > len(words) {
			i = len(words)
		}
		if i > 1 {
			norm = true
		}
		words = append([]string{"git"}, words[i:]...)
	case shells[bin]:
		cmd, found, ok := shellCommand(words)
		switch {
		case !ok:
			p.complex = true
			// Any later word, or run of words, may be the command string.
			for i := 1; i < len(words); i++ {
				p.scan(words[i], depth+1)
				rest := strings.Join(words[i:], " ")
				p.scan(rest, depth+1)
				p.simples = append(p.simples, simple{text: collapse(rest), raw: collapse(rest), norm: true, chain: p.newChain()})
			}
		case found:
			p.scan(cmd, depth+1)
		}
	case bin == "eval":
		p.scan(strings.Join(words[1:], " "), depth+1)
	}
	p.simples = append(p.simples, simple{text: collapse(strings.Join(words, " ")), raw: raw, norm: norm, chain: chain})
}
