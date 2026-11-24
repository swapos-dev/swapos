package claudecode

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/skill"
)

var update = flag.Bool("update", false, "rewrite golden files")

const proj = "/proj"

func loadSkills(t *testing.T) []skill.Skill {
	t.Helper()
	ls := []skill.Layer{{Name: "project", Dir: filepath.Join("testdata", "skills")}}
	ss, err := skill.Resolve(ls)
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

func supported(ss []skill.Skill) []skill.Skill {
	var out []skill.Skill
	for _, s := range ss {
		if s.Supports(Provider) {
			out = append(out, s)
		}
	}
	return out
}

func dump(p Plan) string {
	var b strings.Builder
	for _, w := range p.Writes {
		fmt.Fprintf(&b, "=== write %s\n%s", w.Path, w.Content)
		if !bytes.HasSuffix(w.Content, []byte("\n")) {
			b.WriteString("\n")
		}
	}
	for _, r := range p.Removes {
		fmt.Fprintf(&b, "=== remove %s\n", r)
	}
	return b.String()
}

func TestGolden(t *testing.T) {
	plan, err := Render(loadSkills(t), proj, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := dump(plan)
	golden := filepath.Join("testdata", "plan.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("plan differs from %s (run with -update)\n--- got\n%s", golden, got)
	}
	if strings.Contains(got, "codex-only") && strings.Contains(got, ".claude/skills/codex-only") {
		t.Fatal("skill for another provider was rendered")
	}
}

func TestDeterministic(t *testing.T) {
	ss := loadSkills(t)
	a, err := Render(ss, proj, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Render(ss, proj, Options{})
	if dump(a) != dump(b) {
		t.Fatal("two renders differ")
	}
	// Re-render on top of own output must be stable too.
	var settings, tr []byte
	for _, w := range a.Writes {
		switch {
		case strings.HasSuffix(w.Path, "settings.json"):
			settings = w.Content
		case strings.HasSuffix(w.Path, ".swapos-rendered.json"):
			tr = w.Content
		}
	}
	c, err := Render(ss, proj, Options{Settings: settings, Tracking: tr})
	if err != nil {
		t.Fatal(err)
	}
	if dump(a) == dump(c) {
		t.Fatal("expected settings.json to be unchanged and omitted on the second render")
	}
	for _, w := range c.Writes {
		if strings.HasSuffix(w.Path, "settings.json") {
			t.Fatal("unchanged settings.json must not be rewritten")
		}
	}
	if len(c.Removes) != 0 {
		t.Fatalf("unexpected removes %v", c.Removes)
	}
}

func TestSettingsMergePreservesForeign(t *testing.T) {
	existing := `{
  "model": "x",
  "permissions": {"allow": ["Bash(ls)"]},
  "limit": 12345678901234567890,
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [
        {"type": "command", "command": "./mine.sh"},
        {"type": "command", "command": "swapos hook pretooluse"}
      ]},
      {"matcher": "Edit", "hooks": [{"type": "command", "command": "swapos hook pretooluse"}]}
    ],
    "Stop": [{"hooks": [{"type": "command", "command": "./stop.sh"}]}]
  }
}`
	out, changed, err := renderSettings([]byte(existing), supported(loadSkills(t)))
	if err != nil || !changed {
		t.Fatalf("err=%v changed=%v", err, changed)
	}
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, must := range []string{`"model": "x"`, `"Bash(ls)"`, "12345678901234567890", "./mine.sh", "./stop.sh"} {
		if !strings.Contains(s, must) {
			t.Fatalf("lost %s:\n%s", must, s)
		}
	}
	pre := m["hooks"].(map[string]any)["PreToolUse"].([]any)
	// foreign Bash entry (its owned hook stripped) + one owned Bash entry; the owned-only Edit entry is gone.
	if len(pre) != 2 {
		t.Fatalf("PreToolUse has %d entries:\n%s", len(pre), s)
	}
	if n := strings.Count(s, "swapos hook pretooluse"); n != 1 {
		t.Fatalf("want exactly one owned pretooluse command, got %d:\n%s", n, s)
	}
	if strings.Count(s, "swapos hook posttooluse") != 1 {
		t.Fatalf("want one posttooluse entry:\n%s", s)
	}
}

func TestSettingsRemovedWhenNoSkillsKeepsForeign(t *testing.T) {
	existing := `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"swapos hook posttooluse"}]}]},"a":1}`
	out, changed, err := renderSettings([]byte(existing), nil)
	if err != nil || !changed {
		t.Fatalf("err=%v changed=%v", err, changed)
	}
	if strings.Contains(string(out), "hooks") || !strings.Contains(string(out), `"a": 1`) {
		t.Fatalf("got %s", out)
	}
	if _, changed, _ := renderSettings(nil, nil); changed {
		t.Fatal("no settings and no hooks must write nothing")
	}
}

func TestSettingsInvalid(t *testing.T) {
	if _, _, err := renderSettings([]byte(`{not json`), nil); err == nil {
		t.Fatal("want error")
	}
	if _, _, err := renderSettings([]byte(`{"hooks": []}`), nil); err == nil {
		t.Fatal("want error for non-object hooks")
	}
}

func TestStaleRemovalOnlyOwned(t *testing.T) {
	tr := `{"files": [".claude/skills/old/SKILL.md", ".claude/skills/security-review/SKILL.md", ".claude/swapos.generated.md"]}`
	plan, err := Render(loadSkills(t), proj, Options{Tracking: []byte(tr)})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Removes) != 1 || plan.Removes[0] != "/proj/.claude/skills/old/SKILL.md" {
		t.Fatalf("removes = %v", plan.Removes)
	}
	for _, bad := range []string{
		`{"files": ["../outside"]}`,
		`{"files": [".claude/settings.json"]}`,
		`{"files": ["CLAUDE.md"]}`,
		`{"files": [".claude/skills/../../x"]}`,
	} {
		if _, err := Render(loadSkills(t), proj, Options{Tracking: []byte(bad)}); err == nil {
			t.Fatalf("tracking %s must be rejected", bad)
		}
	}
}

func TestPathEscapeInSkill(t *testing.T) {
	s := skill.Skill{Manifest: skill.Manifest{ID: "x", Version: "1.0.0"}, Layer: "project",
		Files: map[string][]byte{"../evil": []byte("x")}}
	if _, err := Render([]skill.Skill{s}, proj, Options{}); err == nil {
		t.Fatal("want path escape error")
	}
}

func TestApplyEndToEnd(t *testing.T) {
	dir := t.TempDir()
	claudeMd := filepath.Join(dir, "CLAUDE.md")
	foreign := filepath.Join(dir, ".claude", "skills", "mine", "SKILL.md")
	for p, c := range map[string]string{claudeMd: "keep me\n", foreign: "foreign\n"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ss := loadSkills(t)
	run := func(ss []skill.Skill) {
		opt, err := LoadState(dir)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := Render(ss, dir, opt)
		if err != nil {
			t.Fatal(err)
		}
		if err := Apply(plan, dir); err != nil {
			t.Fatal(err)
		}
	}
	run(ss)
	if _, err := os.Stat(filepath.Join(dir, ".claude", "skills", "commit-notes", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	run(ss[:0]) // drop everything
	if _, err := os.Stat(filepath.Join(dir, ".claude", "skills", "commit-notes")); !os.IsNotExist(err) {
		t.Fatalf("stale skill dir should be gone: %v", err)
	}
	for _, p := range []string{claudeMd, foreign} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s must survive: %v", p, err)
		}
	}
	b, _ := os.ReadFile(claudeMd)
	if string(b) != "keep me\n" {
		t.Fatal("CLAUDE.md was edited")
	}
}

func TestApplyRefusesSymlinkAndEscape(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".claude")); err != nil {
		t.Skip("symlinks unavailable")
	}
	plan, err := Render(loadSkills(t), dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Apply(plan, dir); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("want symlink refusal, got %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("wrote through a symlink")
	}
	esc := Plan{Writes: []Write{{Path: filepath.Join(dir, "..", "x"), Content: []byte("x")}}}
	if err := Apply(esc, dir); err == nil {
		t.Fatal("want escape error")
	}
}
