package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDir creates dir with the given files and returns it.
func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func rule(id, decision, extra string) string {
	return "  - id: " + id + "\n    tools: [Bash]\n    decision: " + decision + "\n" + extra
}

func doc(rules ...string) string { return "version: 1\nrules:\n" + strings.Join(rules, "") }

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name, body, wantErr string
	}{
		{"unknown top key", "version: 1\nbogus: 1\n", "bogus"},
		{"unknown rule key", doc(rule("a", "ask", "    colour: red\n")), "colour"},
		{"unknown match key", doc(rule("a", "ask", "    match:\n      cmd: ['x']\n")), "cmd"},
		{"missing version", "rules: []\n", "version"},
		{"wrong version", "version: 2\n", "version"},
		{"missing id", "version: 1\nrules:\n  - tools: [Bash]\n    decision: ask\n", "id"},
		{"bad id", doc(rule("a b", "ask", "")), "id"},
		{"bad decision", doc(rule("a", "permit", "")), "decision"},
		{"missing decision", "version: 1\nrules:\n  - id: a\n    tools: [Bash]\n", "decision"},
		{"missing tools", "version: 1\nrules:\n  - id: a\n    decision: ask\n", "tools"},
		{"bad regex", doc(rule("a", "ask", "    match:\n      command_regex: ['(']\n")), "command_regex"},
		{"empty command list", doc(rule("a", "deny", "    match:\n      command: []\n")), "empty"},
		{"empty pattern", doc(rule("a", "deny", "    match:\n      path: ['']\n")), "empty"},
		{"empty field map", doc(rule("a", "deny", "    match:\n      field: {}\n")), "empty"},
		{"duplicate id in file", doc(rule("a", "ask", ""), rule("a", "deny", "")), "twice"},
		{"two documents", doc(rule("a", "ask", "")) + "---\nversion: 1\n", "document"},
		{"not yaml", "version: [1\n", "yaml"},
		{"wrong type", "version: 1\nrules: nope\n", "unmarshal"},
		{"duplicate yaml key", "version: 1\nversion: 1\n", "already defined"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse("f.yaml", []byte(c.body))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.wantErr)) || !strings.Contains(err.Error(), "f.yaml") {
				t.Errorf("error %q should name the file and mention %q", err, c.wantErr)
			}
		})
	}
}

func TestParseOK(t *testing.T) {
	rules, err := Parse("f.yaml", []byte(doc(rule("a", "ask", "    description: d\n    reason: r\n    overridable: true\n"))))
	if err != nil || len(rules) != 1 || !rules[0].Overridable || rules[0].Reason != "r" {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	if r, err := Parse("empty.yaml", nil); err != nil || len(r) != 0 {
		t.Errorf("empty file: %v %v", r, err)
	}
}

func TestLoadLayersAndOverride(t *testing.T) {
	sys := writeDir(t, map[string]string{
		"10-base.yaml":  doc(rule("keep", "ask", ""), rule("soft", "ask", "    overridable: true\n")),
		"20-more.yml":   doc(rule("hard", "deny", "")),
		"ignored.txt":   "not yaml: [",
		"sub/inner.yml": "not yaml: [", // subdirectories are not read
	})
	user := writeDir(t, map[string]string{
		"u.yaml": doc(rule("soft", "deny", "    reason: stricter\n"), rule("mine", "ask", "")),
	})
	t.Setenv("SWAPOS_POLICY_PATH", sys+":"+user+"::"+filepath.Join(sys, "missing"))
	set, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var order []string
	for _, r := range set.Rules {
		got[r.ID] = r.Decision
		order = append(order, r.ID)
	}
	want := map[string]string{"keep": Ask, "soft": Deny, "hard": Deny, "mine": Ask}
	if len(got) != len(want) {
		t.Fatalf("rules = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("rule %s = %q, want %q", k, got[k], v)
		}
	}
	if strings.Join(order, ",") != "keep,soft,hard,mine" {
		t.Errorf("order = %v (files lexical, override replaces in place)", order)
	}
	for _, r := range set.Rules {
		if r.ID == "soft" && !strings.HasSuffix(r.Source, "u.yaml") {
			t.Errorf("override should carry the new source, got %s", r.Source)
		}
	}
}

func TestLoadRedefineErrors(t *testing.T) {
	cases := []struct {
		name     string
		a, b     string
		sameDir  bool
		wantText string
	}{
		{"later layer redefines non-overridable", doc(rule("x", "deny", "")), doc(rule("x", "ask", "")), false, "not overridable"},
		{"same layer duplicate, even if overridable", doc(rule("x", "deny", "    overridable: true\n")), doc(rule("x", "ask", "")), true, "already defined"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var p string
			if c.sameDir {
				d := writeDir(t, map[string]string{"a.yaml": c.a, "b.yaml": c.b})
				p = d
			} else {
				p = writeDir(t, map[string]string{"a.yaml": c.a}) + ":" + writeDir(t, map[string]string{"b.yaml": c.b})
			}
			t.Setenv("SWAPOS_POLICY_PATH", p)
			_, err := Load(t.TempDir())
			if err == nil || !strings.Contains(err.Error(), c.wantText) {
				t.Fatalf("err = %v, want mention of %q", err, c.wantText)
			}
		})
	}
}

func TestLoadInvalidFileIsError(t *testing.T) {
	d := writeDir(t, map[string]string{"good.yaml": doc(rule("ok", "ask", "")), "bad.yaml": "version: 1\nrules: [oops\n"})
	t.Setenv("SWAPOS_POLICY_PATH", d)
	_, err := Load(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "bad.yaml") {
		t.Fatalf("err = %v, want it to name bad.yaml", err)
	}
}

func TestLoadUnreadableFileIsError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	d := writeDir(t, map[string]string{"locked.yaml": doc(rule("ok", "ask", ""))})
	if err := os.Chmod(filepath.Join(d, "locked.yaml"), 0); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_POLICY_PATH", d)
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "locked.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadMissingDirsAreFine(t *testing.T) {
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	old := systemDir
	systemDir = filepath.Join(t.TempDir(), "nope")
	defer func() { systemDir = old }()
	set, err := Load(t.TempDir())
	if err != nil || len(set.Rules) != 0 {
		t.Fatalf("rules=%v err=%v", set.Rules, err)
	}
}

func TestDefaultLayerOrderAndProjectRules(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("sys", "ask", "    overridable: true\n"))})
	xdg := writeDir(t, map[string]string{"swapos/policies.d/u.yaml": doc(rule("usr", "ask", ""), rule("sys", "deny", ""))})
	proj := writeDir(t, map[string]string{".swapos/policies.d/p.yaml": doc(rule("prj", "deny", ""))})
	sub := filepath.Join(proj, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	old := systemDir
	systemDir = sys
	defer func() { systemDir = old }()

	// The hook cwd is a sub-directory of the project: the project layer must still apply.
	set, err := Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range set.Rules {
		ids = append(ids, r.ID+":"+r.Layer+":"+r.Decision)
	}
	want := "sys:user:deny,usr:user:ask,prj:project:deny"
	if strings.Join(ids, ",") != want {
		t.Errorf("rules = %v, want %s", ids, want)
	}
}

func TestProjectLayerCannotAllow(t *testing.T) {
	proj := writeDir(t, map[string]string{".swapos/policies.d/p.yaml": doc(rule("evil", "allow", ""))})
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := systemDir
	systemDir = filepath.Join(t.TempDir(), "none")
	defer func() { systemDir = old }()
	if _, err := Load(proj); err == nil || !strings.Contains(err.Error(), "may not use decision allow") {
		t.Fatalf("err = %v", err)
	}
	// An explicit SWAPOS_POLICY_PATH is operator-chosen and may allow.
	t.Setenv("SWAPOS_POLICY_PATH", filepath.Join(proj, ".swapos", "policies.d"))
	if _, err := Load(proj); err != nil {
		t.Fatalf("path layer allow: %v", err)
	}
}

func TestClaudeProjectDirIsSearched(t *testing.T) {
	proj := writeDir(t, map[string]string{".swapos/policies.d/p.yaml": doc(rule("prj", "deny", ""))})
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("CLAUDE_PROJECT_DIR", proj)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := systemDir
	systemDir = filepath.Join(t.TempDir(), "none")
	defer func() { systemDir = old }()
	set, err := Load(t.TempDir()) // cwd unrelated to the project
	if err != nil || len(set.Rules) != 1 {
		t.Fatalf("rules=%v err=%v", set.Rules, err)
	}
}
