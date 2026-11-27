//go:build linux

package firstboot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// applyWorld is a booted image with a mounted data volume. adduser, chpasswd and
// doas are fakes that edit the account files. Home directories made by the fake
// belong to the user running the test, so the fake owner function reports them
// as the admin's.
type applyWorld struct {
	s     *system
	calls []string
	fail  string // the tool that fails
	// homeOwner is the owner reported for everything below /home.
	homeOwner int
	chowned   map[string]string
}

func newApplyWorld(t *testing.T) *applyWorld {
	t.Helper()
	w := &applyWorld{s: testSystem(t), homeOwner: 1001, chowned: map[string]string{}}
	s := w.s
	write(t, s.mountinfo, rootMount+"30 21 254:16 / "+s.dataDir+" rw - ext4 "+s.devDir+"/vdb rw\n", 0o644)
	write(t, s.passwd, "root:x:0:0:root:/root:/bin/sh\n"+
		"daemon:x:2:2:daemon:/sbin:/sbin/nologin\n"+
		"swapos-job:x:900:900::/var/lib/swapos-job:/sbin/nologin\n"+
		"nobody:x:65534:65534:nobody:/:/sbin/nologin\n", 0o644)
	write(t, s.group, "root:x:0:\nwheel:x:10:\nswapos-job:x:900:\n", 0o644)
	write(t, s.shadow, "root:!:1:0:99999:7:::\n", 0o640)
	s.fileOwner = func(fi fs.FileInfo) (int, bool) {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && w.underHome(st.Ino) {
			return w.homeOwner, true
		}
		return statOwner(fi)
	}
	s.chown = func(f *os.File, uid, gid int) error {
		name := filepath.Base(f.Name())
		if strings.HasSuffix(name, ".tmp") {
			name = strings.Split(name, ".tmp")[0]
		}
		w.chowned[name] = strconv.Itoa(uid) + ":" + strconv.Itoa(gid)
		return nil
	}
	s.run = func(_ context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
		if argv[0] == toolBlkid && slices.Contains(argv, "LABEL") { // only reads
			return []byte(dataLabel + "\n"), 0, nil
		}
		w.calls = append(w.calls, strings.Join(argv, " ")+"|"+string(stdin))
		if argv[0] == w.fail {
			return []byte("boom"), 1, nil
		}
		switch argv[0] {
		case toolAdduser:
			name := argv[len(argv)-1]
			appendTo(t, s.passwd, name+":x:1001:1001::"+argv[3]+":/bin/sh\n")
			appendTo(t, s.group, name+":x:1001:\n")
			appendTo(t, s.shadow, name+":!:1:0:99999:7:::\n")
			mkdir(t, argv[3], 0o755)
		case toolChpass:
			name, hash, _ := strings.Cut(strings.TrimSuffix(string(stdin), "\n"), ":")
			lines := strings.Split(read(t, s.shadow), "\n")
			for i, l := range lines {
				if f := strings.Split(l, ":"); f[0] == name {
					f[1] = hash
					lines[i] = strings.Join(f, ":")
				}
			}
			write(t, s.shadow, strings.Join(lines, "\n"), 0o640)
		case toolDoas:
			if argv[1] != "-C" || !strings.HasSuffix(argv[2], ".tmp") {
				t.Errorf("doas %v", argv)
			}
		default:
			t.Errorf("unexpected command %v", argv)
		}
		return nil, 0, nil
	}
	return w
}

// underHome reports whether the inode is a file below the home base.
func (w *applyWorld) underHome(ino uint64) bool {
	found := false
	_ = filepath.WalkDir(w.s.homeBase, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == w.s.homeBase {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.Sys().(*syscall.Stat_t).Ino == ino {
			found = true
		}
		return nil
	})
	return found
}

func appendTo(t *testing.T, path, line string) {
	t.Helper()
	write(t, path, read(t, path)+line, 0o644)
}

// configure saves an admin with one fresh key and returns the key line.
func (w *applyWorld) configure(t *testing.T, name string) string {
	t.Helper()
	key := newKey(t) + " me@laptop"
	must(t, w.s.saveAdminConfig(adminConfig{Version: 1, Username: name, SSHKeys: []string{key}}))
	return key
}

// addUser adds an account the way tiny-cloud would have.
func (w *applyWorld) addUser(t *testing.T, name string, uid, gid int, home, hash string) {
	t.Helper()
	appendTo(t, w.s.passwd, name+":x:"+strconv.Itoa(uid)+":"+strconv.Itoa(gid)+"::"+home+":/bin/sh\n")
	appendTo(t, w.s.shadow, name+":"+hash+":1:0:99999:7:::\n")
}

func (w *applyWorld) doasPath() string { return filepath.Join(w.s.doasDir, doasFile) }

func (w *applyWorld) noDoasRule(t *testing.T) {
	t.Helper()
	if entries, err := os.ReadDir(w.s.doasDir); err != nil || len(entries) != 0 {
		t.Errorf("doas.d has %v (%v), want nothing", entries, err)
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	must(t, err)
	return fi.Mode() & (os.ModePerm | os.ModeSetgid)
}

func TestApplyCreatesTheAdmin(t *testing.T) {
	w := newApplyWorld(t)
	key := w.configure(t, "admin")
	name, err := w.s.apply(context.Background())
	if err != nil || name != "admin" {
		t.Fatalf("apply = %q, %v", name, err)
	}
	home := filepath.Join(w.s.homeBase, "admin")
	want := []string{
		toolAdduser + " -D -h " + home + " -s /bin/sh admin|",
		toolChpass + " -e|admin:*\n",
	}
	if len(w.calls) != 3 || !slices.Equal(w.calls[:2], want) || !strings.HasPrefix(w.calls[2], toolDoas+" -C ") {
		t.Errorf("commands %q", w.calls)
	}
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	if got := read(t, keys); got != key+"\n" {
		t.Errorf("authorized_keys = %q", got)
	}
	for path, m := range map[string]os.FileMode{home: 0o700, filepath.Dir(keys): 0o700, keys: 0o600, w.doasPath(): 0o640} {
		if got := mode(t, path); got != m {
			t.Errorf("%s mode %v, want %v", path, got, m)
		}
	}
	for _, n := range []string{".ssh", ".authorized_keys"} {
		found := false
		for k, v := range w.chowned {
			if strings.HasPrefix(k, n) {
				found = v == "1001:1001"
			}
		}
		if !found {
			t.Errorf("%s was not given to the admin: %v", n, w.chowned)
		}
	}
	if got := read(t, w.doasPath()); !strings.HasSuffix(got, "\npermit nopass \"admin\"\n") ||
		strings.Count(got, "permit") != 1 {
		t.Errorf("doas rule %q", got)
	}

	// A second run changes nothing and creates nobody.
	w.calls = nil
	if _, err := w.s.apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := read(t, keys); got != key+"\n" {
		t.Errorf("authorized_keys after a second run = %q", got)
	}
	if len(w.calls) != 1 || !strings.HasPrefix(w.calls[0], toolDoas) {
		t.Errorf("second run ran %q", w.calls)
	}
}

func TestApplyKeepsTheKeysOfAnExistingUser(t *testing.T) {
	for hash, wantChpasswd := range map[string]bool{"*": false, "!": true, "!$6$x$y": true, "": true, "$6$x$y": false} {
		t.Run("hash "+hash, func(t *testing.T) {
			w := newApplyWorld(t)
			key := w.configure(t, "alpine")
			home := filepath.Join(w.s.homeBase, "alpine")
			w.addUser(t, "alpine", 1001, 1001, home, hash)
			seed := newKey(t) + " from-seed"
			keys := filepath.Join(home, ".ssh", "authorized_keys")
			write(t, keys, seed, 0o600) // no final newline
			if _, err := w.s.apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := read(t, keys); got != seed+"\n"+key+"\n" {
				t.Errorf("authorized_keys = %q", got)
			}
			var chpasswd, adduser bool
			for _, c := range w.calls {
				chpasswd = chpasswd || strings.HasPrefix(c, toolChpass)
				adduser = adduser || strings.HasPrefix(c, toolAdduser)
			}
			if adduser || chpasswd != wantChpasswd {
				t.Errorf("commands %q, want chpasswd %v", w.calls, wantChpasswd)
			}
		})
	}
}

func TestMergeKeys(t *testing.T) {
	a, err := ParsePublicKey(newKey(t) + " new-comment")
	must(t, err)
	old := a.Type + " " + a.Blob + " old-comment\n"
	if got := string(mergeKeys([]byte(old), []PublicKey{a, a})); got != old {
		t.Errorf("duplicated a key: %q", got)
	}
	if got := string(mergeKeys(nil, []PublicKey{a, a})); got != a.Line()+"\n" {
		t.Errorf("from nothing: %q", got)
	}
	// A line with options is not the plain key.
	restricted := "restrict " + a.Line() + "\n"
	if got := string(mergeKeys([]byte(restricted), []PublicKey{a})); got != restricted+a.Line()+"\n" {
		t.Errorf("with options: %q", got)
	}
}

func TestApplyRefusesAccounts(t *testing.T) {
	cases := map[string]func(t *testing.T, w *applyWorld){
		"daemon": func(*testing.T, *applyWorld) {},
		"nobody": func(*testing.T, *applyWorld) {},
		"wheel":  func(*testing.T, *applyWorld) {}, // a group of that name
		"sys": func(t *testing.T, w *applyWorld) {
			w.addUser(t, "sys", 999, 999, filepath.Join(w.s.homeBase, "sys"), "*")
		},
		"rootgroup": func(t *testing.T, w *applyWorld) {
			w.addUser(t, "rootgroup", 1001, 0, filepath.Join(w.s.homeBase, "rootgroup"), "*")
		},
		"jobgroup": func(t *testing.T, w *applyWorld) {
			w.addUser(t, "jobgroup", 1001, 900, filepath.Join(w.s.homeBase, "jobgroup"), "*")
		},
		"elsewhere": func(t *testing.T, w *applyWorld) { w.addUser(t, "elsewhere", 1001, 1001, "/", "*") },
		"dotdot": func(t *testing.T, w *applyWorld) {
			w.addUser(t, "dotdot", 1001, 1001, w.s.homeBase+"/..", "*")
		},
		"leftover": func(t *testing.T, w *applyWorld) { mkdir(t, filepath.Join(w.s.homeBase, "leftover"), 0o755) },
		"badfile":  func(t *testing.T, w *applyWorld) { appendTo(t, w.s.passwd, "garbage\n") },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			w := newApplyWorld(t)
			w.configure(t, name)
			setup(t, w)
			if _, err := w.s.apply(context.Background()); err == nil {
				t.Fatal("applied")
			}
			if len(w.calls) != 0 {
				t.Errorf("ran %q", w.calls)
			}
			w.noDoasRule(t)
		})
	}
}

func TestApplyDoesNotFollowLinksInTheHome(t *testing.T) {
	cases := map[string]func(t *testing.T, w *applyWorld, home, outside string){
		"home is a link": func(t *testing.T, _ *applyWorld, home, outside string) {
			must(t, os.Symlink(outside, home))
		},
		".ssh is a link": func(t *testing.T, _ *applyWorld, home, outside string) {
			mkdir(t, home, 0o700)
			must(t, os.Symlink(outside, filepath.Join(home, ".ssh")))
		},
		"authorized_keys is a link": func(t *testing.T, _ *applyWorld, home, outside string) {
			mkdir(t, filepath.Join(home, ".ssh"), 0o700)
			must(t, os.Symlink(filepath.Join(outside, "target"), filepath.Join(home, ".ssh", "authorized_keys")))
		},
		"authorized_keys is a hard link": func(t *testing.T, _ *applyWorld, home, outside string) {
			mkdir(t, filepath.Join(home, ".ssh"), 0o700)
			must(t, os.Link(filepath.Join(outside, "target"), filepath.Join(home, ".ssh", "authorized_keys")))
		},
		"authorized_keys is a fifo": func(t *testing.T, _ *applyWorld, home, _ string) {
			mkdir(t, filepath.Join(home, ".ssh"), 0o700)
			must(t, syscall.Mkfifo(filepath.Join(home, ".ssh", "authorized_keys"), 0o600))
		},
		"home of somebody else": func(t *testing.T, w *applyWorld, home, _ string) {
			mkdir(t, home, 0o700)
			w.homeOwner = 4242
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			w := newApplyWorld(t)
			w.configure(t, "alpine")
			home := filepath.Join(w.s.homeBase, "alpine")
			w.addUser(t, "alpine", 1001, 1001, home, "*")
			outside := t.TempDir()
			write(t, filepath.Join(outside, "target"), "secret\n", 0o644)
			setup(t, w, home, outside)
			if _, err := w.s.apply(context.Background()); err == nil {
				t.Fatal("applied")
			}
			if got := read(t, filepath.Join(outside, "target")); got != "secret\n" {
				t.Errorf("the target changed: %q", got)
			}
			entries, err := os.ReadDir(outside)
			must(t, err)
			if len(entries) != 1 || mode(t, filepath.Join(outside, "target")) != 0o644 {
				t.Errorf("the link target was touched: %v", entries)
			}
			w.noDoasRule(t)
		})
	}
}

func TestApplyGivesNoDoasWhenSomethingFails(t *testing.T) {
	for _, tool := range []string{toolAdduser, toolChpass, toolDoas} {
		t.Run(tool, func(t *testing.T) {
			w := newApplyWorld(t)
			w.configure(t, "admin")
			w.fail = tool
			if _, err := w.s.apply(context.Background()); err == nil {
				t.Fatal("applied")
			}
			w.noDoasRule(t)
		})
	}
}

func TestApplyRefusesAWritableDoasDir(t *testing.T) {
	w := newApplyWorld(t)
	w.configure(t, "admin")
	must(t, os.Chmod(w.s.doasDir, 0o777))
	if _, err := w.s.apply(context.Background()); err == nil {
		t.Fatal("applied")
	}
	w.noDoasRule(t)
}

func TestApplyWithABrokenOrMissingConfigChangesNothing(t *testing.T) {
	ctx := context.Background()

	w := newApplyWorld(t)
	if _, err := w.s.apply(ctx); !errors.Is(err, errNotConfigured) {
		t.Errorf("no config: %v", err)
	}

	w = newApplyWorld(t)
	w.configure(t, "admin")
	write(t, w.s.adminPath(), `{"version":1,"username":"admin; rm -rf /","ssh_keys":[]}`, 0o600)
	if _, err := w.s.apply(ctx); err == nil || errors.Is(err, errNotConfigured) {
		t.Errorf("broken config: %v", err)
	}
	if len(w.calls) != 0 {
		t.Errorf("ran %q", w.calls)
	}
	w.noDoasRule(t)

	// Without the data volume the directory on the root file system is ignored.
	w = newApplyWorld(t)
	w.configure(t, "admin")
	write(t, w.s.mountinfo, rootMount, 0o644)
	if _, err := w.s.apply(ctx); !errors.Is(err, errNoDataVolume) {
		t.Errorf("no data volume: %v", err)
	}
	write(t, w.s.mountinfo, rootMount+"30 21 0:30 / "+w.s.dataDir+" rw - tmpfs tmpfs rw\n", 0o644)
	if _, err := w.s.apply(ctx); err == nil {
		t.Error("applied from a tmpfs")
	}
	if len(w.calls) != 0 {
		t.Errorf("ran %q", w.calls)
	}
}
