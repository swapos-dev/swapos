package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/audit/emit"
	"github.com/swapos-dev/swapos/internal/hook"
)

// Request is one tool call to evaluate.
type Request struct {
	Tool  string
	Input json.RawMessage
	Cwd   string
}

// Matched is one rule that matched a request.
type Matched struct {
	ID       string
	Decision string
	Reason   string
	Source   string
}

// Result is the merged outcome. Decision is hook.DecisionNone when no rule matched.
type Result struct {
	Decision string
	Matches  []Matched
}

func rank(d string) int {
	switch d {
	case Deny:
		return 3
	case Ask:
		return 2
	case Allow:
		return 1
	}
	return 0
}

// Reason renders the rules behind the winning decision.
func (r *Result) Reason() string {
	var parts []string
	for _, m := range r.Matches {
		if m.Decision != r.Decision {
			continue
		}
		s := m.ID
		if m.Reason != "" {
			s += " (" + m.Reason + ")"
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return ""
	}
	return "swapos policy " + r.Decision + ": " + strings.Join(parts, "; ")
}

// Evaluate merges the decisions of every matching rule: deny > ask > allow. No
// matching rule yields DecisionNone. An undecodable tool_input is an error.
func Evaluate(rules []*Rule, req Request) (*Result, error) {
	fields, err := stringFields(req.Input)
	if err != nil {
		return nil, err
	}
	e := &evalCtx{req: req, fields: fields}
	res := &Result{Decision: hook.DecisionNone}
	for _, r := range rules {
		if !e.matches(r) {
			continue
		}
		res.Matches = append(res.Matches, Matched{r.ID, r.Decision, r.Reason, r.Source})
		if rank(r.Decision) > rank(res.Decision) {
			res.Decision = r.Decision
		}
	}
	if e.err != nil {
		return nil, e.err
	}
	return res, nil
}

// stringFields returns the top-level string fields of tool_input.
func stringFields(raw json.RawMessage) (map[string]string, error) {
	out := map[string]string{}
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("tool_input is not a JSON object: %w", err)
	}
	for k, v := range m {
		var s string
		if json.Unmarshal(v, &s) == nil {
			out[k] = s
		} else if string(v) != "null" {
			out[nonString+k] = ""
		}
	}
	return out, nil
}

// nonString prefixes the key of a tool_input field that is present but not a string.
const nonString = "\x00nonstring:"

type evalCtx struct {
	req    Request
	fields map[string]string
	cmd    *parsed
	err    error
}

// checkTypes fails (fail safe, the hook asks) when a field the rule inspects is
// present with a non-string value: we cannot judge what the tool will do with it.
func (e *evalCtx) checkTypes(r *Rule) {
	var refs []string
	if r.hasCmd {
		refs = append(refs, "command")
	}
	if r.hasPath {
		refs = append(refs, pathFields...)
	}
	for k := range r.fields {
		refs = append(refs, k)
	}
	for _, k := range refs {
		if _, bad := e.fields[nonString+k]; bad && e.err == nil {
			e.err = fmt.Errorf("rule %q: tool_input field %q is not a string", r.ID, k)
		}
	}
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func (e *evalCtx) matches(r *Rule) bool {
	if !anyMatch(r.tools, e.req.Tool) {
		return false
	}
	e.checkTypes(r)
	if e.err != nil {
		return false
	}
	if r.hasCmd && !e.matchCommand(r) {
		return false
	}
	if r.hasPath && !e.matchPath(r) {
		return false
	}
	for k, res := range r.fields {
		v, ok := e.fields[k]
		if !ok || !anyMatch(res, v) {
			return false
		}
	}
	return true
}

func (e *evalCtx) matchCommand(r *Rule) bool {
	cmd, ok := e.fields["command"]
	if !ok {
		return false
	}
	if e.cmd == nil {
		e.cmd = parseCommand(cmd)
	}
	sat := func(text string) bool {
		return (len(r.cmd) == 0 || anyMatch(r.cmd, text)) && (len(r.cmdRe) == 0 || anyMatch(r.cmdRe, text))
	}
	if r.Decision == Allow {
		// Fail safe: an allow rule must cover EVERY command in the line, never a
		// line the tokenizer could not fully model, and never a segment whose
		// normalization removed anything (git options, VAR=, wrappers, ./binary).
		if e.cmd.complex || len(e.cmd.simples) == 0 {
			return false
		}
		for _, s := range e.cmd.simples {
			if s.norm || !sat(s.text) {
				return false
			}
		}
		return true
	}
	for _, s := range e.cmd.simples {
		if sat(s.text) || sat(s.raw) {
			return true
		}
	}
	for _, c := range e.cmd.chains() {
		if sat(c) {
			return true
		}
	}
	return sat(strings.Join(strings.Fields(cmd), " "))
}

var pathFields = []string{"file_path", "path", "notebook_path"}

// matchPath: deny/ask rules match if ANY candidate of ANY path field matches. An
// allow rule must match EVERY populated path field, and for each one both the
// absolute path as written and the symlink-resolved path.
func (e *evalCtx) matchPath(r *Rule) bool {
	populated := 0
	for _, f := range pathFields {
		v, ok := e.fields[f]
		if !ok || v == "" {
			continue
		}
		populated++
		any, strict := pathCandidates(v, e.req.Cwd)
		if r.Decision == Allow {
			for _, c := range strict {
				if !anyMatch(r.paths, c) {
					return false
				}
			}
			if len(strict) == 0 {
				return false
			}
			continue
		}
		for _, c := range any {
			if anyMatch(r.paths, c) {
				return true
			}
		}
	}
	return r.Decision == Allow && populated > 0
}

// pathCandidates returns the cleaned forms of p to test. any: as written, made
// absolute against cwd, and symlink-resolved. strict: only the absolute and the
// resolved forms (relative spellings prove nothing for an allow).
func pathCandidates(p, cwd string) (any, strict []string) {
	p = expandHome(p)
	add := func(list *[]string, s string) {
		if s == "" {
			return
		}
		for _, x := range *list {
			if x == s {
				return
			}
		}
		*list = append(*list, s)
	}
	add(&any, path.Clean(p))
	abs := p
	if !filepath.IsAbs(p) && cwd != "" {
		abs = filepath.Join(cwd, p)
	}
	if filepath.IsAbs(abs) {
		abs = filepath.Clean(abs)
		add(&any, abs)
		add(&strict, abs)
		if r := resolvePath(abs, 0); r != "" {
			add(&any, r)
			add(&strict, r)
		}
	}
	return any, strict
}

// resolvePath resolves symlinks in abs even when the tail does not exist yet: it
// walks up to the nearest existing ancestor, resolves that, and re-appends the
// rest. A dangling symlink on the way is followed by hand. Returns "" on failure.
func resolvePath(abs string, depth int) string {
	if depth > 10 {
		return ""
	}
	rest := ""
	for p := abs; ; {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			t, err := os.Readlink(p)
			if err != nil {
				return ""
			}
			if !filepath.IsAbs(t) {
				t = filepath.Join(filepath.Dir(p), t)
			}
			return resolvePath(filepath.Join(t, rest), depth+1)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// Handler is the PreToolUse handler: load policies for in.Cwd, evaluate the tool
// call, and answer. Any error makes the hook answer `ask` (ADR-0009 §5).
func Handler(ctx context.Context, in *hook.Input) (*hook.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cwd := in.Cwd
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, errors.New("no cwd in hook input and none available: " + err.Error())
		}
		cwd = wd
	}
	set, err := Load(cwd)
	if err != nil {
		auditCall(ctx, in, cwd, audit.Error, err.Error(), nil)
		return nil, err
	}
	res, err := Evaluate(set.Rules, Request{Tool: in.ToolName, Input: in.ToolInput, Cwd: cwd})
	if err != nil {
		auditCall(ctx, in, cwd, audit.Error, err.Error(), nil)
		return nil, err
	}
	if res.Decision == hook.DecisionNone {
		return nil, nil
	}
	reason := res.Reason()
	auditCall(ctx, in, cwd, res.Decision, reason, res.Matches)
	return &hook.Output{Decision: res.Decision, Reason: reason}, nil
}

// auditCall reports one decision to the audit log. It returns nothing and
// cannot change the decision: emit.Emit swallows every failure and is bounded
// by its own timeout.
func auditCall(ctx context.Context, in *hook.Input, cwd, decision, reason string, matches []Matched) {
	defer func() { _ = recover() }() // a bug in auditing must not turn a deny into an ask
	rules := make([]audit.Rule, 0, len(matches))
	for _, m := range matches {
		rules = append(rules, audit.Rule{ID: m.ID, Decision: m.Decision, Source: m.Source})
	}
	emit.Emit(ctx, audit.Record{
		Time: time.Now(), SessionID: in.SessionID, AgentID: in.AgentID, ToolUseID: in.ToolUseID,
		Tool: in.ToolName, Cwd: cwd, Decision: decision, Rules: rules, Reason: reason,
		InputSHA256: audit.Digest(in.ToolInput), Summary: audit.Summary(in.ToolName, in.ToolInput),
	})
}

// Register installs the policy handler on PreToolUse.
func Register() {
	hook.Register(hook.EventPreToolUse, "policy", Handler)
}
