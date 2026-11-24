package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFileName)
	in := map[string]accountState{
		"a": {Drained: true},
		"b": {ExpiresAt: "2026-12-18T00:00:00Z"},
		"c": {}, // empty entries are not written
	}
	if err := saveState(path, in); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stat = %v, %v", fi, err)
	}
	out, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || !out["a"].Drained || out["b"].ExpiresAt != "2026-12-18T00:00:00Z" {
		t.Fatalf("loaded = %+v", out)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".accounts-state-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// overwriting keeps 0600
	if err := saveState(path, map[string]accountState{}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode after rewrite = %v", fi.Mode())
	}
}

func TestLoadStateMissingIsEmpty(t *testing.T) {
	out, err := loadState(filepath.Join(t.TempDir(), "none.json"))
	if err != nil || len(out) != 0 {
		t.Fatalf("= %v, %v", out, err)
	}
}

func TestLoadStateRejects(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := `{"version":1,"accounts":{}}`
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(write("target.json", good, 0o600), link); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ path, want string }{
		"mode":      {write("mode.json", good, 0o644), "0600"},
		"json":      {write("json.json", "{", 0o600), "state file"},
		"version":   {write("ver.json", `{"version":2}`, 0o600), "version 2"},
		"expires":   {write("exp.json", `{"version":1,"accounts":{"a":{"expires_at":"soon"}}}`, 0o600), "bad expires_at"},
		"too large": {write("big.json", `{"version":1,"pad":"`+strings.Repeat("x", maxStateSize)+`"}`, 0o600), "larger than"},
		"symlink":   {link, "symlink is refused"},
		"directory": {dir, "not a regular file"},
	}
	for name, c := range cases {
		if _, err := loadState(c.path); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// a state file without an accounts key loads as empty
	out, err := loadState(write("noacc.json", `{"version":1}`, 0o600))
	if err != nil || out == nil || len(out) != 0 {
		t.Fatalf("no accounts key = %v, %v", out, err)
	}
}

func TestSaveStateFailsWithoutDir(t *testing.T) {
	if err := saveState(filepath.Join(t.TempDir(), "missing", StateFileName), nil); err == nil {
		t.Fatal("saveState into a missing directory succeeded")
	}
}
