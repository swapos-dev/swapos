package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillCLI(t *testing.T) {
	proj := t.TempDir()
	sk := filepath.Join(proj, ".swapos", "skills", "demo")
	if err := os.MkdirAll(sk, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sk, "swapos.yaml"), []byte("id: demo\nversion: 0.1.0\nhooks: [{event: pretooluse, matcher: Bash}]\n"), 0o644)
	os.WriteFile(filepath.Join(sk, "SKILL.md"), []byte("---\nname: demo\ndescription: demo skill\n---\n"), 0o644)
	t.Setenv("SWAPOS_SKILL_PATH", filepath.Join(proj, ".swapos", "skills"))

	var out, errb bytes.Buffer
	if rc := runSkill([]string{"list", "--dir", proj}, &out, &errb); rc != 0 || !strings.Contains(out.String(), "demo") {
		t.Fatalf("list rc=%d out=%s err=%s", rc, out.String(), errb.String())
	}
	out.Reset()
	if rc := runSkill([]string{"render", "--dir", proj, "--dry-run"}, &out, &errb); rc != 0 || !strings.Contains(out.String(), "settings.json") {
		t.Fatalf("dry-run rc=%d out=%s err=%s", rc, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(proj, ".claude")); err == nil {
		t.Fatal("dry-run wrote files")
	}
	if rc := runSkill([]string{"render", "--dir", proj}, &out, &errb); rc != 0 {
		t.Fatalf("render rc=%d err=%s", rc, errb.String())
	}
	if _, err := os.Stat(filepath.Join(proj, ".claude", "skills", "demo", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if rc := runSkill([]string{"bogus"}, &out, &errb); rc != 2 {
		t.Fatalf("rc=%d", rc)
	}
}
