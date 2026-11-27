//go:build linux

package firstboot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func testConfig(t *testing.T) adminConfig {
	return adminConfig{Version: 1, Username: "admin", SSHKeys: []string{newKey(t) + " me@laptop"}}
}

func savedConfig(t *testing.T) (*system, adminConfig) {
	t.Helper()
	s := testSystem(t)
	c := testConfig(t)
	if err := s.saveAdminConfig(c); err != nil {
		t.Fatal(err)
	}
	return s, c
}

func TestSaveAndLoadAdminConfig(t *testing.T) {
	s, c := savedConfig(t)
	got, err := s.loadAdminConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != c.Username || len(got.SSHKeys) != 1 || got.SSHKeys[0] != c.SSHKeys[0] {
		t.Fatalf("loaded %+v, want %+v", got, c)
	}
	for path, want := range map[string]os.FileMode{filepath.Dir(s.adminPath()): 0o700, s.adminPath(): 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode %04o, want %04o", path, fi.Mode().Perm(), want)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(s.adminPath()))
	if err != nil || len(entries) != 1 {
		t.Errorf("config dir has %v (%v), want only admin.json", entries, err)
	}
}

func TestSaveRefusesInvalidConfig(t *testing.T) {
	s := testSystem(t)
	c := testConfig(t)
	c.Username = "root"
	if err := s.saveAdminConfig(c); err == nil {
		t.Fatal("saved a config for root")
	}
	if _, err := s.loadAdminConfig(); !errors.Is(err, errNotConfigured) {
		t.Fatalf("load = %v, want errNotConfigured", err)
	}
}

func TestSaveRefusesSymlinkedConfigDir(t *testing.T) {
	s := testSystem(t)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(s.dataDir, "config")); err != nil {
		t.Fatal(err)
	}
	if err := s.saveAdminConfig(testConfig(t)); err == nil {
		t.Fatal("saved through a symlink")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote into the link target: %v", entries)
	}
}

func TestLoadRefusesUnsafeFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, s *system){
		"file symlink": func(t *testing.T, s *system) {
			real := s.adminPath() + ".real"
			must(t, os.Rename(s.adminPath(), real))
			must(t, os.Symlink(real, s.adminPath()))
		},
		"config dir symlink": func(t *testing.T, s *system) {
			dir := filepath.Dir(s.adminPath())
			must(t, os.Rename(dir, dir+".real"))
			must(t, os.Symlink(dir+".real", dir))
		},
		"data dir symlink": func(t *testing.T, s *system) {
			must(t, os.Rename(s.dataDir, s.dataDir+".real"))
			must(t, os.Symlink(s.dataDir+".real", s.dataDir))
		},
		"file group writable":  func(t *testing.T, s *system) { must(t, os.Chmod(s.adminPath(), 0o620)) },
		"file world writable":  func(t *testing.T, s *system) { must(t, os.Chmod(s.adminPath(), 0o602)) },
		"dir group writable":   func(t *testing.T, s *system) { must(t, os.Chmod(filepath.Dir(s.adminPath()), 0o770)) },
		"dir world writable":   func(t *testing.T, s *system) { must(t, os.Chmod(filepath.Dir(s.adminPath()), 0o707)) },
		"data world writable":  func(t *testing.T, s *system) { must(t, os.Chmod(s.dataDir, 0o777)) },
		"hard link":            func(t *testing.T, s *system) { must(t, os.Link(s.adminPath(), s.adminPath()+".2")) },
		"wrong owner of files": func(_ *testing.T, s *system) { s.ownerUID++ },
		"wrong owner of the file only": func(_ *testing.T, s *system) {
			s.fileOwner = func(fi fs.FileInfo) (int, bool) {
				if fi.Name() == adminFileName {
					return s.ownerUID + 1, true
				}
				return statOwner(fi)
			}
		},
		"fifo": func(t *testing.T, s *system) {
			must(t, os.Remove(s.adminPath()))
			must(t, syscall.Mkfifo(s.adminPath(), 0o600))
		},
		"directory": func(t *testing.T, s *system) {
			must(t, os.Remove(s.adminPath()))
			must(t, os.Mkdir(s.adminPath(), 0o700))
		},
		"too large": func(t *testing.T, s *system) {
			write(t, s.adminPath(), strings.Repeat(" ", maxConfigBytes+1), 0o600)
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := savedConfig(t)
			breakIt(t, s)
			_, err := s.loadAdminConfig()
			if err == nil || errors.Is(err, errNotConfigured) {
				t.Fatalf("load = %v, want a refusal", err)
			}
		})
	}
}

func TestDecodeAdminConfigRefuses(t *testing.T) {
	key := newKey(t)
	good := `{"version":1,"username":"admin","ssh_keys":["` + key + `"]}`
	if _, err := decodeAdminConfig([]byte(good + "\n")); err != nil {
		t.Fatalf("the good config: %v", err)
	}
	cases := map[string]string{
		"empty":           ``,
		"not an object":   `[1]`,
		"null":            `null`,
		"truncated":       good[:len(good)-1],
		"unknown field":   `{"version":1,"username":"admin","ssh_keys":["` + key + `"],"shell":"/bin/sh"}`,
		"case variant":    `{"version":1,"Username":"admin","ssh_keys":["` + key + `"]}`,
		"duplicate field": `{"version":1,"username":"admin","username":"other","ssh_keys":["` + key + `"]}`,
		"trailing object": good + `{}`,
		"trailing text":   good + `x`,
		"trailing brace":  good + `}`,
		"no version":      `{"username":"admin","ssh_keys":["` + key + `"]}`,
		"future version":  `{"version":2,"username":"admin","ssh_keys":["` + key + `"]}`,
		"root":            `{"version":1,"username":"root","ssh_keys":["` + key + `"]}`,
		"bad name":        `{"version":1,"username":"a b","ssh_keys":["` + key + `"]}`,
		"name with quote": `{"version":1,"username":"a\"","ssh_keys":["` + key + `"]}`,
		"no keys":         `{"version":1,"username":"admin","ssh_keys":[]}`,
		"null keys":       `{"version":1,"username":"admin","ssh_keys":null}`,
		"null key":        `{"version":1,"username":"admin","ssh_keys":[null]}`,
		"key options":     `{"version":1,"username":"admin","ssh_keys":["restrict ` + key + `"]}`,
		"two lines":       `{"version":1,"username":"admin","ssh_keys":["` + key + `\n` + key + `"]}`,
		"extra spaces":    `{"version":1,"username":"admin","ssh_keys":["` + key + ` "]}`,
		"too many keys": `{"version":1,"username":"admin","ssh_keys":["` +
			strings.Repeat(key+`","`, maxKeys) + key + `"]}`,
	}
	for name, in := range cases {
		if _, err := decodeAdminConfig([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
