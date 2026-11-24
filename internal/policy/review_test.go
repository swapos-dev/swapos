package policy

// Regression tests for the SWAPOS-46 commander review (items 1-7).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/hook"
)

func decide(t *testing.T, rules []*Rule, tool, input, cwd string) string {
	t.Helper()
	return eval(t, rules, tool, input, cwd).Decision
}

func bashIn(c string) string { return cmdInput(c) }

const forceRules = `version: 1
rules:
  - id: no-force
    tools: [Bash]
    decision: ask
    match:
      command_regex: ['^git push (.* )?(--force|-f)( |$)']
`

// Item 1: a project rule may not reuse an id, even of an overridable rule; the
// handler then errors, which the hook turns into ask (ADR-0009 §5).
func TestReviewProjectCannotOverrideOverridable(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": `version: 1
rules:
  - {id: no-force-push, tools: [Bash], decision: deny, overridable: true, match: {command: ['git push -f*']}}
`})
	proj := writeDir(t, map[string]string{".swapos/policies.d/p.yaml": `version: 1
rules:
  - {id: no-force-push, tools: [Bash], decision: ask, match: {command: ['never-matches-anything']}}
`})
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	old := systemDir
	systemDir = sys
	defer func() { systemDir = old }()

	if _, err := Load(proj); err == nil || !strings.Contains(err.Error(), "project policies cannot override") {
		t.Fatalf("Load err = %v", err)
	}
	in := &hook.Input{Cwd: proj, ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"git push -f"}`)}
	if _, err := Handler(context.Background(), in); err == nil {
		t.Fatal("handler must fail so the hook answers ask")
	}
}

// Items 2, 3 and the wrapper-flag case of 7: allow never looks past normalization.
func TestReviewAllowRejectsNormalizedSegments(t *testing.T) {
	rules := mustParse(t, `version: 1
rules:
  - {id: ok, tools: [Bash], decision: allow, match: {command: ['git status*']}}
`)
	for _, c := range []string{
		"git -c core.fsmonitor=/tmp/x.sh status",
		"git -C /tmp/x status",
		"git --exec-path=/tmp/x status",
		"git --git-dir=/tmp/x status",
		"git --work-tree=/tmp/x status",
		"FOO=1 git status",
		"LD_PRELOAD=/tmp/e.so git status",
		"sudo git status",
		"env git status",
		"nohup git status",
		"timeout 5 git status",
		"echo | xargs git status",
		"./git status",
		"/tmp/x/git status",
		"env -S 'evil' git status",
		"env --split-string=evil git status",
		"env -Sevil git status",
		"sudo --weird-flag git status",
	} {
		if got := decide(t, rules, "Bash", bashIn(c), "/w"); got == hook.DecisionAllow {
			t.Errorf("%q must not be allowed", c)
		}
	}
	if got := decide(t, rules, "Bash", bashIn("git status -sb"), "/w"); got != hook.DecisionAllow {
		t.Errorf("plain git status should still be allowed, got %q", got)
	}
}

// Item 2 (deny/ask still see the normalized form) and item 3 (env -S is parsed).
func TestReviewDenySeesNormalizedAndEnvSplit(t *testing.T) {
	rules := mustParse(t, forceRules)
	for _, c := range []string{
		"env -S 'git push -f' ",
		"env --split-string='git push --force'",
		"env -S'git push -f'",
		"env -i -S 'git push -f'",
		"git -c a=b push -f",
	} {
		if got := decide(t, rules, "Bash", bashIn(c), "/w"); got != hook.DecisionAsk {
			t.Errorf("%q -> %q, want ask", c, got)
		}
	}
}

// Item 4: shell -c detection scans all options.
func TestReviewShellDashC(t *testing.T) {
	rules := mustParse(t, forceRules)
	for _, c := range []string{
		"bash -o pipefail -c 'git push --force'",
		"sh -ec 'git push -f'",
		"bash -O extglob -c 'git push -f'",
		"bash --norc --noprofile -c 'git push -f'",
		"bash +o history -c 'git push -f'",
		"zsh -l -c 'git push -f'",
		"bash --rcfile /dev/null -c 'git push -f'",
		"bash -oc pipefail 'git push -f'", // not understood: the later words become candidates
	} {
		if got := decide(t, rules, "Bash", bashIn(c), "/w"); got != hook.DecisionAsk {
			t.Errorf("%q -> %q, want ask", c, got)
		}
	}
}

// Item 5: past maxDepth the remaining text is still a candidate.
func TestReviewDepthOverflowStillMatches(t *testing.T) {
	rules := mustParse(t, forceRules)
	cmd := strings.Repeat("eval ", 9) + "git push --force"
	if got := decide(t, rules, "Bash", bashIn(cmd), "/w"); got != hook.DecisionAsk {
		t.Errorf("-> %q, want ask", got)
	}
	allow := mustParse(t, `version: 1
rules:
  - {id: a, tools: [Bash], decision: allow, match: {command: ['*']}}
`)
	if got := decide(t, allow, "Bash", bashIn(cmd), "/w"); got == hook.DecisionAllow {
		t.Error("overflowing line must not be allowed")
	}
}

// Item 6a: resolve through a symlink even when the tail does not exist.
func TestReviewSymlinkWithMissingTail(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "protected")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(target)
	rules := mustParse(t, "version: 1\nrules:\n  - {id: p, tools: [Write], decision: deny, match: {path: ['"+real+"/**']}}\n")
	for _, p := range []string{"link/newdir/file", "link/a/b/c/file", "link/file"} {
		in := `{"file_path":"` + filepath.Join(dir, p) + `"}`
		if got := decide(t, rules, "Write", in, dir); got != hook.DecisionDeny {
			t.Errorf("%s -> %q", p, got)
		}
	}
	// A dangling symlink whose target does not exist yet.
	if err := os.Symlink(filepath.Join(real, "later"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	in := `{"file_path":"` + filepath.Join(dir, "dangling", "x") + `"}`
	if got := decide(t, rules, "Write", in, dir); got != hook.DecisionDeny {
		t.Errorf("dangling symlink -> %q", got)
	}
}

// Item 6b: allow path rules need every candidate and every populated field.
func TestReviewAllowPathStrict(t *testing.T) {
	proj := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(proj, "link")); err != nil {
		t.Fatal(err)
	}
	realProj, _ := filepath.EvalSymlinks(proj)
	rules := mustParse(t, "version: 1\nrules:\n  - {id: a, tools: [Write, Read], decision: allow, match: {path: ['"+proj+"/**', '"+realProj+"/**']}}\n")

	if got := decide(t, rules, "Write", `{"file_path":"`+proj+`/ok.txt"}`, proj); got != hook.DecisionAllow {
		t.Errorf("plain file -> %q", got)
	}
	if got := decide(t, rules, "Write", `{"file_path":"ok.txt"}`, proj); got != hook.DecisionAllow {
		t.Errorf("relative file -> %q", got)
	}
	if got := decide(t, rules, "Write", `{"file_path":"`+proj+`/link/file"}`, proj); got == hook.DecisionAllow {
		t.Error("write through a symlink pointing outside must not be allowed")
	}
	if got := decide(t, rules, "Read", `{"file_path":"`+proj+`/a","path":"/etc/passwd"}`, proj); got == hook.DecisionAllow {
		t.Error("every populated path field must match")
	}
	if got := decide(t, rules, "Read", `{"content":"x"}`, proj); got == hook.DecisionAllow {
		t.Error("no path field -> no allow")
	}
}

// Item 7: a non-string value in a field a rule inspects is an evaluation error.
func TestReviewNonStringFieldIsError(t *testing.T) {
	rules := mustParse(t, `version: 1
rules:
  - {id: c, tools: [Bash], decision: deny, match: {command: ['rm *']}}
  - {id: p, tools: [Write], decision: ask, match: {path: ['/etc/**']}}
  - {id: f, tools: [WebFetch], decision: ask, match: {field: {url: ['http://*']}}}
`)
	for _, tc := range [][2]string{
		{"Bash", `{"command":["rm","-rf","/"]}`},
		{"Bash", `{"command":5}`},
		{"Write", `{"file_path":["/etc/passwd"]}`},
		{"WebFetch", `{"url":{"a":1}}`},
	} {
		if _, err := Evaluate(rules, Request{Tool: tc[0], Input: json.RawMessage(tc[1])}); err == nil {
			t.Errorf("%s %s: expected an error", tc[0], tc[1])
		}
	}
	// A field no rule for this tool inspects is fine.
	if _, err := Evaluate(rules, Request{Tool: "Bash", Input: json.RawMessage(`{"command":"ls","timeout":5}`)}); err != nil {
		t.Error(err)
	}
}
