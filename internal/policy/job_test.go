package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// jobEnv puts the process in job mode with a controlled system dir, HOME and
// XDG layer, and makes the test's own uid the trusted one.
func jobEnv(t *testing.T, sys, xdg string) {
	t.Helper()
	t.Setenv(EnvJobID, "job-1")
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	oldDir, oldUID := systemDir, trustedUID
	systemDir, trustedUID = sys, uint32(os.Geteuid())
	t.Cleanup(func() { systemDir, trustedUID = oldDir, oldUID })
}

func TestJobModeUserLayerCannotAllow(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "ask", ""))})
	xdg := writeDir(t, map[string]string{"swapos/policies.d/u.yaml": doc(rule("loosen", "allow", ""))})
	jobEnv(t, sys, xdg)
	_, err := Load(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "may not use decision allow") {
		t.Fatalf("err = %v, want the HOME layer's allow refused", err)
	}
}

func TestJobModeUserLayerCannotOverride(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("soft", "deny", "    overridable: true\n"))})
	xdg := writeDir(t, map[string]string{"swapos/policies.d/u.yaml": doc(rule("soft", "ask", ""))})
	jobEnv(t, sys, xdg)
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "cannot override") {
		t.Fatalf("err = %v", err)
	}
}

func TestJobModeUserLayerMayRestrict(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "ask", ""))})
	xdg := writeDir(t, map[string]string{"swapos/policies.d/u.yaml": doc(rule("extra", "deny", ""))})
	jobEnv(t, sys, xdg)
	set, err := Load(t.TempDir())
	if err != nil || len(set.Rules) != 2 {
		t.Fatalf("rules=%v err=%v", set.Rules, err)
	}
}

func TestJobModeIgnoresPolicyPath(t *testing.T) {
	permissive := writeDir(t, map[string]string{"p.yaml": doc(rule("open", "allow", ""))})
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "deny", ""))})
	jobEnv(t, sys, t.TempDir())
	t.Setenv("SWAPOS_POLICY_PATH", permissive)
	set, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Rules) != 1 || set.Rules[0].ID != "base" {
		t.Fatalf("SWAPOS_POLICY_PATH must be ignored in job mode, got %v", set.Rules)
	}
}

func TestNonJobModeUnchanged(t *testing.T) {
	permissive := writeDir(t, map[string]string{"p.yaml": doc(rule("open", "allow", ""))})
	t.Setenv(EnvJobID, "")
	t.Setenv("SWAPOS_POLICY_PATH", permissive)
	set, err := Load(t.TempDir())
	if err != nil || len(set.Rules) != 1 || set.Rules[0].Decision != Allow {
		t.Fatalf("rules=%v err=%v", set.Rules, err)
	}
	// The user layer may still allow outside job mode.
	xdg := writeDir(t, map[string]string{"swapos/policies.d/u.yaml": doc(rule("mine", "allow", ""))})
	t.Setenv("SWAPOS_POLICY_PATH", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	old := systemDir
	systemDir = filepath.Join(t.TempDir(), "none")
	defer func() { systemDir = old }()
	if _, err := Load(t.TempDir()); err != nil {
		t.Fatalf("user layer allow outside job mode: %v", err)
	}
}

func TestJobModeSystemDirMustBeClosed(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "ask", ""))})
	jobEnv(t, sys, t.TempDir())
	if err := os.Chmod(sys, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Fatalf("writable system dir: err = %v", err)
	}
	if err := os.Chmod(sys, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(sys, "s.yaml"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "s.yaml") {
		t.Fatalf("writable system file: err = %v", err)
	}
}

func TestJobModeSystemDirWrongOwner(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "ask", ""))})
	jobEnv(t, sys, t.TempDir())
	trustedUID = uint32(os.Geteuid()) + 1 // the dir is now owned by "someone else"
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("err = %v", err)
	}
}

func TestJobModeSystemSymlinkRefused(t *testing.T) {
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "ask", ""))})
	other := writeDir(t, map[string]string{"o.yaml": doc(rule("o", "allow", ""))})
	if err := os.Symlink(filepath.Join(other, "o.yaml"), filepath.Join(sys, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	jobEnv(t, sys, t.TempDir())
	if _, err := Load(t.TempDir()); err == nil || !strings.Contains(err.Error(), "link.yaml") {
		t.Fatalf("err = %v", err)
	}
}
