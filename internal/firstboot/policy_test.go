//go:build linux

package firstboot

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const goodPolicy = "accounts:\n  - name: main\n    kind: subscription\n"

func (w *applyWorld) savedPolicyPath() string {
	return filepath.Join(w.s.dataDir, configDirName, policyFileName)
}

// savePolicy puts a saved policy on the data volume as root would have.
func (w *applyWorld) savePolicy(t *testing.T, content string, mode os.FileMode) {
	t.Helper()
	mkdir(t, filepath.Dir(w.savedPolicyPath()), 0o700)
	write(t, w.savedPolicyPath(), content, mode)
}

func (w *applyWorld) boot(t *testing.T) (int, string) {
	t.Helper()
	var out bytes.Buffer
	rc := w.s.bootApply(context.Background(), &out)
	return rc, out.String()
}

func (w *applyWorld) noEtcPolicy(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(w.s.accountsFile); !os.IsNotExist(err) {
		t.Errorf("%s exists or cannot be checked: %v", w.s.accountsFile, err)
	}
}

func TestApplyInstallsTheSavedPolicy(t *testing.T) {
	w := newApplyWorld(t)
	w.savePolicy(t, goodPolicy, 0o600)
	rc, out := w.boot(t)
	if rc != 0 || !strings.Contains(out, "account policy installed") {
		t.Fatalf("rc %d:\n%s", rc, out)
	}
	if got := read(t, w.s.accountsFile); got != goodPolicy {
		t.Errorf("installed %q", got)
	}
	if m := mode(t, w.s.accountsFile); m != 0o644 {
		t.Errorf("mode %v", m)
	}
	entries, _ := os.ReadDir(filepath.Dir(w.s.accountsFile))
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
	// Again, as on the next boot with a fresh /etc: the same result.
	if err := os.Remove(w.s.accountsFile); err != nil {
		t.Fatal(err)
	}
	if rc, out = w.boot(t); rc != 0 || read(t, w.s.accountsFile) != goodPolicy {
		t.Errorf("second boot: rc %d\n%s", rc, out)
	}
}

func TestApplyLeavesAPolicyFromUserData(t *testing.T) {
	w := newApplyWorld(t)
	w.savePolicy(t, goodPolicy, 0o600)
	const mine = "pool:\n  enabled: false\n"
	write(t, w.s.accountsFile, mine, 0o644)
	rc, out := w.boot(t)
	if rc != 0 || !strings.Contains(out, "was not installed") || !strings.Contains(out, "provided at boot") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	if got := read(t, w.s.accountsFile); got != mine {
		t.Errorf("the file was replaced: %q", got)
	}
}

func TestApplyWithoutASavedPolicyIsQuiet(t *testing.T) {
	w := newApplyWorld(t)
	w.configure(t, "admin") // a config directory without accounts.yaml
	_, out := w.boot(t)
	if strings.Contains(out, "policy") || strings.Contains(out, "FAILED") {
		t.Errorf("output:\n%s", out)
	}
	w.noEtcPolicy(t)

	w = newApplyWorld(t) // no config directory at all
	rc, out := w.boot(t)
	if rc != 0 || strings.Contains(out, "policy") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	w.noEtcPolicy(t)
}

func TestApplyRefusesARejectedPolicy(t *testing.T) {
	const secret = "SECRETVALUE-4711"
	cases := map[string]func(t *testing.T, w *applyWorld){
		"symlink": func(t *testing.T, w *applyWorld) {
			target := filepath.Join(t.TempDir(), "elsewhere.yaml")
			write(t, target, goodPolicy, 0o600)
			mkdir(t, filepath.Dir(w.savedPolicyPath()), 0o700)
			if err := os.Symlink(target, w.savedPolicyPath()); err != nil {
				t.Fatal(err)
			}
		},
		"group writable": func(t *testing.T, w *applyWorld) { w.savePolicy(t, goodPolicy, 0o620) },
		"world writable": func(t *testing.T, w *applyWorld) { w.savePolicy(t, goodPolicy, 0o602) },
		"foreign owner": func(t *testing.T, w *applyWorld) {
			w.savePolicy(t, goodPolicy, 0o600)
			orig := w.s.fileOwner
			w.s.fileOwner = func(fi fs.FileInfo) (int, bool) {
				uid, ok := orig(fi)
				if fi.Name() == policyFileName {
					return uid + 1, ok
				}
				return uid, ok
			}
		},
		"directory": func(t *testing.T, w *applyWorld) { mkdir(t, w.savedPolicyPath(), 0o700) },
		"oversize": func(t *testing.T, w *applyWorld) {
			w.savePolicy(t, goodPolicy+"#"+strings.Repeat("x", maxPolicyBytes), 0o600)
		},
		"unknown key": func(t *testing.T, w *applyWorld) { w.savePolicy(t, "bogus: "+secret+"\n", 0o600) },
		"wrong type":  func(t *testing.T, w *applyWorld) { w.savePolicy(t, "policy:\n  concurrency: "+secret+"\n", 0o600) },
		"credential key": func(t *testing.T, w *applyWorld) {
			w.savePolicy(t, goodPolicy+"    token: "+secret+"\n", 0o600)
		},
		"not yaml": func(t *testing.T, w *applyWorld) { w.savePolicy(t, "a: [\n"+secret, 0o600) },
		"bad account": func(t *testing.T, w *applyWorld) {
			w.savePolicy(t, "accounts:\n  - name: Bad Name "+secret+"\n    kind: subscription\n", 0o600)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			w := newApplyWorld(t)
			setup(t, w)
			rc, out := w.boot(t)
			if rc != 1 || !strings.Contains(out, "FAILED") || !strings.Contains(out, "account policy was not installed") {
				t.Errorf("rc %d:\n%s", rc, out)
			}
			notContains(t, "output", out, secret)
			w.noEtcPolicy(t)
		})
	}
}

func TestApplyRefusesAPolicyOnAForeignVolume(t *testing.T) {
	w := newApplyWorld(t)
	w.savePolicy(t, goodPolicy, 0o600)
	write(t, w.s.mountinfo, rootMount+"30 21 0:30 / "+w.s.dataDir+" rw - tmpfs tmpfs rw\n", 0o644)
	if rc, out := w.boot(t); rc != 1 || !strings.Contains(out, "FAILED") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	w.noEtcPolicy(t)
	// No data volume at all is not a failure.
	write(t, w.s.mountinfo, rootMount, 0o644)
	if rc, out := w.boot(t); rc != 0 || strings.Contains(out, "FAILED") {
		t.Errorf("no volume: rc %d:\n%s", rc, out)
	}
}

func TestPolicyStepRunsWithoutAnAdmin(t *testing.T) {
	w := newApplyWorld(t)
	w.savePolicy(t, goodPolicy, 0o600) // no admin.json beside it
	rc, out := w.boot(t)
	if rc != 0 || !strings.Contains(out, "no admin is configured") || !strings.Contains(out, "account policy installed") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	if read(t, w.s.accountsFile) != goodPolicy {
		t.Error("not installed")
	}
}

func TestPolicyStepRunsWhenTheAdminFails(t *testing.T) {
	w := newApplyWorld(t)
	w.configure(t, "daemon") // a system account: apply refuses it
	w.savePolicy(t, goodPolicy, 0o600)
	rc, out := w.boot(t)
	if rc != 1 || !strings.Contains(out, "FAILED") || !strings.Contains(out, "account policy installed") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	if read(t, w.s.accountsFile) != goodPolicy {
		t.Error("not installed")
	}
	w.noDoasRule(t)
}

func TestAdminSurvivesARejectedPolicy(t *testing.T) {
	w := newApplyWorld(t)
	w.configure(t, "ops")
	w.savePolicy(t, "bogus: 1\n", 0o600)
	rc, out := w.boot(t)
	if rc != 1 || !strings.Contains(out, "swapos-admin: ok user=ops") || !strings.Contains(out, "FAILED") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	if _, err := os.Stat(w.doasPath()); err != nil {
		t.Errorf("the admin was undone: %v", err)
	}
	w.noEtcPolicy(t)
}

// --- wizard step D ----------------------------------------------------------

func policyWizard(t *testing.T, w *applyWorld, input string) (*wizard, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	w.s.secretDir = t.TempDir()
	return &wizard{s: w.s, in: bufio.NewReader(strings.NewReader(input)), out: &out}, &out
}

func TestAgentStepWritesAPolicyOnlyWhenAbsent(t *testing.T) {
	w := newApplyWorld(t)
	login := writeLogin(t, loginJSON())
	wz, out := policyWizard(t, w, "main\n"+login+"\ny\n")
	if err := wz.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	saved := read(t, w.savedPolicyPath())
	if saved != string(minimalPolicy("main")) {
		t.Errorf("saved %q", saved)
	}
	if m := mode(t, w.savedPolicyPath()); m != 0o600 {
		t.Errorf("mode %v", m)
	}
	if read(t, w.s.accountsFile) != saved {
		t.Error("not installed into /etc right away")
	}
	notContains(t, "output", out.String(), testToken)
	if !strings.Contains(out.String(), "Installed it as") {
		t.Errorf("output:\n%s", out)
	}

	// The operator's own file is never rewritten; the lines to add are printed.
	const mine = "accounts:\n  - name: other\n    kind: subscription\n"
	write(t, w.savedPolicyPath(), mine, 0o600)
	if err := os.Remove(w.s.accountsFile); err != nil {
		t.Fatal(err)
	}
	wz, out = policyWizard(t, w, "second\n"+login+"\ny\n")
	if err := wz.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := read(t, w.savedPolicyPath()); got != mine {
		t.Errorf("the saved policy was rewritten: %q", got)
	}
	w.noEtcPolicy(t)
	for _, want := range []string{"is kept as it is", "name: second", "kind: subscription"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestAgentStepKeepsAPolicyFromUserData(t *testing.T) {
	w := newApplyWorld(t)
	const mine = "pool:\n  enabled: false\n"
	write(t, w.s.accountsFile, mine, 0o644)
	wz, out := policyWizard(t, w, "main\n"+writeLogin(t, loginJSON())+"\ny\n")
	if err := wz.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if read(t, w.s.accountsFile) != mine {
		t.Error("the /etc file was replaced")
	}
	if read(t, w.savedPolicyPath()) != string(minimalPolicy("main")) {
		t.Error("the policy was not saved")
	}
	if !strings.Contains(out.String(), "already exists") || !strings.Contains(out.String(), "name: main") {
		t.Errorf("output:\n%s", out)
	}
}

func TestApplyRefusesANonRegularEtcPolicy(t *testing.T) {
	w := newApplyWorld(t)
	w.savePolicy(t, goodPolicy, 0o600)
	if err := os.MkdirAll(filepath.Dir(w.s.accountsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), w.s.accountsFile); err != nil {
		t.Fatal(err)
	}
	rc, out := w.boot(t)
	if rc == 0 || !strings.Contains(out, "not a regular file") {
		t.Errorf("rc %d:\n%s", rc, out)
	}
	if fi, err := os.Lstat(w.s.accountsFile); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the link was touched: %v", err)
	}
}

func TestInstallNeverReplacesAFileThatAppeared(t *testing.T) {
	w := newApplyWorld(t)
	if err := os.MkdirAll(filepath.Dir(w.s.accountsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(filepath.Dir(w.s.accountsFile))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const mine = "pool:\n  enabled: false\n"
	write(t, w.s.accountsFile, mine, 0o644)
	// The check already ran; the write itself must not replace the file.
	err = w.s.writeNew(dir, filepath.Base(w.s.accountsFile), []byte(goodPolicy), w.s.ownerUID, w.s.ownerGID, policyFileMode)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("writeNew over an existing file: %v", err)
	}
	if got := read(t, w.s.accountsFile); got != mine {
		t.Errorf("the file was replaced: %q", got)
	}
	ents, _ := os.ReadDir(filepath.Dir(w.s.accountsFile))
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
}

func TestPolicyReasonHidesFileContent(t *testing.T) {
	cases := []string{
		"yaml: unmarshal errors:\n  line 3: field secretvalue123 not found in type account.Config",
		`account "secretvalue123": bad name`,
		strings.Repeat("é", 150),
	}
	for _, c := range cases {
		got := policyReason(errors.New(c))
		if strings.Contains(got, "secretvalue123") || !utf8.ValidString(got) {
			t.Errorf("policyReason(%q) = %q", c, got)
		}
	}
}

// noNoreplace makes renameat2 act as on a file system without RENAME_NOREPLACE.
func noNoreplace(t *testing.T) {
	t.Helper()
	orig := renameat2
	renameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		if flags&unix.RENAME_NOREPLACE != 0 {
			return unix.EINVAL
		}
		return orig(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	t.Cleanup(func() { renameat2 = orig })
}

func TestWriteNewWithoutRenameNoreplace(t *testing.T) {
	noNoreplace(t)
	w := newApplyWorld(t)
	parent := filepath.Dir(w.s.accountsFile)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	name := filepath.Base(w.s.accountsFile)
	if err := w.s.writeNew(dir, name, []byte(goodPolicy), w.s.ownerUID, w.s.ownerGID, policyFileMode); err != nil {
		t.Fatalf("writeNew with the link fallback: %v", err)
	}
	if got := read(t, w.s.accountsFile); got != goodPolicy {
		t.Errorf("content %q", got)
	}
	fi, err := os.Stat(w.s.accountsFile)
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Nlink != 1 || fi.Mode().Perm() != policyFileMode {
		t.Errorf("links %d, mode %v", st.Nlink, fi.Mode().Perm())
	}
	// The fallback never replaces either.
	err = w.s.writeNew(dir, name, []byte("accounts: []\n"), w.s.ownerUID, w.s.ownerGID, policyFileMode)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second writeNew: %v", err)
	}
	if got := read(t, w.s.accountsFile); got != goodPolicy {
		t.Errorf("the file was replaced: %q", got)
	}
	ents, _ := os.ReadDir(parent)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
}

func TestWriteNewPolicyRefusesANonRegularFileThatAppeared(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%v", fallback), func(t *testing.T) {
			if fallback {
				noNoreplace(t)
			}
			w := newApplyWorld(t)
			parent := filepath.Dir(w.s.accountsFile)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			dir, err := os.Open(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			// A symlink appeared after policyProvided ran.
			if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), w.s.accountsFile); err != nil {
				t.Fatal(err)
			}
			out, err := w.s.writeNewPolicy(dir, []byte(goodPolicy))
			if err == nil || out == policyKept {
				t.Fatalf("writeNewPolicy over a symlink: outcome %v, err %v", out, err)
			}
			if fi, err := os.Lstat(w.s.accountsFile); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("the symlink was replaced: %v %v", fi, err)
			}
		})
	}
}
