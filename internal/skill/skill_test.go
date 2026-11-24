package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mk creates <root>/<id> with a manifest and SKILL.md and returns the skill dir.
func mk(t *testing.T, root, id, manifestExtra string) string {
	t.Helper()
	d := filepath.Join(root, id)
	writeFile(t, filepath.Join(d, "swapos.yaml"), "id: "+id+"\nversion: 1.0.0\n"+manifestExtra)
	writeFile(t, filepath.Join(d, "SKILL.md"), "---\nname: "+id+"\ndescription: does "+id+"\n---\nbody\n")
	return d
}

func TestLoadGood(t *testing.T) {
	d := mk(t, t.TempDir(), "sec-review", `source: {repo: example.org/x/y, ref: v1.0.0}
license: Apache-2.0
providers: [claude-code]
requires: {tools: [Bash], mcp: [memory]}
permissions: {network: false, write: ["**"]}
triggers: ["review"]
hooks:
  - {event: pretooluse, matcher: Bash}
`)
	writeFile(t, filepath.Join(d, "refs", "a.md"), "ref")
	s, err := Load(d)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "sec-review" || s.Description != "does sec-review" || len(s.Hooks) != 1 {
		t.Fatalf("unexpected skill %+v", s)
	}
	if got := strings.Join(s.FileNames(), ","); got != "SKILL.md,refs/a.md" {
		t.Fatalf("files = %s", got)
	}
	if !s.Supports("claude-code") || s.Supports("codex") {
		t.Fatal("Supports wrong")
	}
}

func TestLoadBad(t *testing.T) {
	cases := []struct {
		name, manifest, skillmd, wantFile, wantField string
	}{
		{"missing version", "id: a\n", "", "swapos.yaml", "version"},
		{"bad semver", "id: a\nversion: 1.2\n", "", "swapos.yaml", "version"},
		{"bad id", "id: A_b\nversion: 1.0.0\n", "", "swapos.yaml", "id"},
		{"id vs dir", "id: other\nversion: 1.0.0\n", "", "swapos.yaml", "id"},
		{"unknown key", "id: a\nversion: 1.0.0\nbogus: 1\n", "", "swapos.yaml", "bogus"},
		{"bad event", "id: a\nversion: 1.0.0\nhooks: [{event: nope}]\n", "", "swapos.yaml", "hooks[0].event"},
		{"source both", "id: a\nversion: 1.0.0\nsource: {repo: example.org/x, ref: v1, oci: \"example.org/y@sha256:00\"}\n", "", "swapos.yaml", "source"},
		{"source repo no ref", "id: a\nversion: 1.0.0\nsource: {repo: example.org/x}\n", "", "swapos.yaml", "source.ref"},
		{"mcp provider name", "id: a\nversion: 1.0.0\nrequires: {mcp: [Memory Server]}\n", "", "swapos.yaml", "requires.mcp[0]"},
		{"no frontmatter", "id: a\nversion: 1.0.0\n", "just text\n", "SKILL.md", "frontmatter"},
		{"name mismatch", "id: a\nversion: 1.0.0\n", "---\nname: b\ndescription: d\n---\n", "SKILL.md", "name"},
		{"no description", "id: a\nversion: 1.0.0\n", "---\nname: a\n---\n", "SKILL.md", "description"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := filepath.Join(t.TempDir(), "a")
			writeFile(t, filepath.Join(d, "swapos.yaml"), c.manifest)
			sm := c.skillmd
			if sm == "" {
				sm = "---\nname: a\ndescription: d\n---\n"
			}
			writeFile(t, filepath.Join(d, "SKILL.md"), sm)
			_, err := Load(d)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), c.wantFile) || !strings.Contains(err.Error(), c.wantField) {
				t.Fatalf("error %q should name %q and %q", err, c.wantFile, c.wantField)
			}
		})
	}
}

func TestLoadRejectsSymlink(t *testing.T) {
	d := mk(t, t.TempDir(), "a", "")
	if err := os.Symlink("/etc/hostname", filepath.Join(d, "link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := Load(d); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("want symlink error, got %v", err)
	}
}

func TestLayerOverrideAndDisable(t *testing.T) {
	sys, user, proj := t.TempDir(), t.TempDir(), t.TempDir()
	mk(t, sys, "alpha", "")
	mk(t, sys, "beta", "")
	mk(t, sys, "gamma", "")
	d := mk(t, user, "alpha", "")
	writeFile(t, filepath.Join(d, "extra.md"), "x")
	mk(t, proj, "delta", "")
	writeFile(t, filepath.Join(proj, "skills.yaml"), "disabled: [beta]\n")

	layers := []Layer{{"system", sys}, {"user", user}, {"project", proj}, {"missing", filepath.Join(proj, "nope")}}
	got, err := Resolve(layers)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	byID := map[string]Skill{}
	for _, s := range got {
		ids = append(ids, s.ID)
		byID[s.ID] = s
	}
	if strings.Join(ids, ",") != "alpha,delta,gamma" {
		t.Fatalf("ids = %v", ids)
	}
	if a := byID["alpha"]; a.Layer != "user" || a.Overrides != "system" || len(a.Files) != 2 {
		t.Fatalf("alpha = layer %s overrides %s files %d", a.Layer, a.Overrides, len(a.Files))
	}
	if g := byID["gamma"]; g.Layer != "system" || g.Overrides != "" {
		t.Fatalf("gamma = %+v", g.Layer)
	}
}

func TestLayerConfigErrors(t *testing.T) {
	l := t.TempDir()
	writeFile(t, filepath.Join(l, "skills.yaml"), "disabled: [Bad_ID]\n")
	if _, err := Resolve([]Layer{{"x", l}}); err == nil || !strings.Contains(err.Error(), "disabled[0]") {
		t.Fatalf("got %v", err)
	}
	writeFile(t, filepath.Join(l, "skills.yaml"), "enabled: [a]\n")
	if _, err := Resolve([]Layer{{"x", l}}); err == nil {
		t.Fatal("unknown key must fail")
	}
}

func TestDefaultLayers(t *testing.T) {
	env := map[string]string{"XDG_CONFIG_HOME": "/xdg"}
	ls := DefaultLayers("/p", func(k string) string { return env[k] })
	want := []Layer{
		{"system", "/usr/share/swapos/skills"},
		{"org", "/etc/swapos/skills"},
		{"user", "/xdg/swapos/skills"},
		{"project", "/p/.swapos/skills"},
	}
	if len(ls) != len(want) {
		t.Fatalf("got %v", ls)
	}
	for i := range want {
		if ls[i] != want[i] {
			t.Fatalf("layer %d = %v", i, ls[i])
		}
	}
	env["SWAPOS_SKILL_PATH"] = "/a:/b"
	ls = DefaultLayers("/p", func(k string) string { return env[k] })
	if len(ls) != 2 || ls[0].Dir != "/a" || ls[1].Dir != "/b" {
		t.Fatalf("path override: %v", ls)
	}
}
