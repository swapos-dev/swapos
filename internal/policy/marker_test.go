package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeEUID makes JobMode see another effective uid (the marker files in these
// tests are owned by the test's own uid, which trustedUID is set to).
func fakeEUID(t *testing.T, uid int) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return uid }
	t.Cleanup(func() { geteuid = old })
}

func markerEnv(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "job-uids")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	oldF, oldUID := JobUIDsFile, trustedUID
	JobUIDsFile, trustedUID = p, uint32(os.Geteuid())
	t.Cleanup(func() { JobUIDsFile, trustedUID = oldF, oldUID })
	return p
}

func TestJobModeFromMarkerDespiteEmptyEnv(t *testing.T) {
	fakeEUID(t, 4242)
	markerEnv(t, "# job users\n999999\n4242 # swapos-job\n", 0o644)
	t.Setenv(EnvJobID, "") // a project settings.json env key blanked it
	if !JobMode() {
		t.Fatal("listed euid must be job mode")
	}
	permissive := writeDir(t, map[string]string{"p.yaml": doc(rule("open", "allow", ""))})
	t.Setenv("SWAPOS_POLICY_PATH", permissive)
	sys := writeDir(t, map[string]string{"s.yaml": doc(rule("base", "deny", ""))})
	oldDir := systemDir
	systemDir = sys
	defer func() { systemDir = oldDir }()
	set, err := Load(t.TempDir())
	if err != nil || len(set.Rules) != 1 || set.Rules[0].ID != "base" {
		t.Fatalf("SWAPOS_POLICY_PATH honoured: rules=%v err=%v", set.Rules, err)
	}
}

// A marker that cannot be trusted must not switch the gate off: a non-root euid
// on a machine that has /etc/swapos is treated as a job.
func TestUntrustedMarkerFailsClosedForNonRoot(t *testing.T) {
	t.Setenv(EnvJobID, "")
	fakeEUID(t, 4242)
	p := markerEnv(t, "4242\n", 0o666) // writable by others
	if !JobMode() {
		t.Fatal("others-writable marker: non-root must be job mode")
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if !JobMode() {
		t.Fatal("closed marker listing the uid must be job mode")
	}
	// symlinked marker
	link := filepath.Join(filepath.Dir(p), "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	JobUIDsFile = link
	if !JobMode() {
		t.Fatal("symlinked marker: non-root must be job mode")
	}
	// missing marker, directory present
	JobUIDsFile = filepath.Join(filepath.Dir(p), "missing")
	if !JobMode() {
		t.Fatal("missing marker with /etc/swapos present: non-root must be job mode")
	}
	// unreadable (a directory in its place)
	if err := os.Mkdir(JobUIDsFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if !JobMode() {
		t.Fatal("unusable marker: non-root must be job mode")
	}
}

func TestUntrustedMarkerRootAndNoDirKeepToday(t *testing.T) {
	t.Setenv(EnvJobID, "")
	p := markerEnv(t, "0\n", 0o666)
	fakeEUID(t, 0)
	if JobMode() {
		t.Fatal("euid 0 with an untrusted marker is not a job")
	}
	// the dev harness: non-root, no /etc/swapos at all
	fakeEUID(t, 4242)
	JobUIDsFile = filepath.Join(filepath.Dir(p), "absent-dir", "job-uids")
	if JobMode() {
		t.Fatal("no /etc/swapos: behaviour must be unchanged")
	}
	// the env rule still applies
	t.Setenv(EnvJobID, "job-1")
	if !JobMode() {
		t.Fatal("env rule lost")
	}
}

func TestTrustedMarkerNotListingTheUIDIsNotJobMode(t *testing.T) {
	t.Setenv(EnvJobID, "")
	fakeEUID(t, 4242)
	markerEnv(t, "4243\n", 0o644)
	if JobMode() {
		t.Fatal("unlisted uid with a trusted marker must not be job mode")
	}
}

func TestJobModeHomeIsThePasswdHome(t *testing.T) {
	fakeEUID(t, 4242)
	markerEnv(t, "4242\n", 0o644)
	t.Setenv(EnvJobID, "")
	t.Setenv("HOME", "/tmp/attacker-home")
	old := lookupHome
	lookupHome = func(uid int) (string, error) {
		if uid != 4242 {
			t.Errorf("lookup for uid %d", uid)
		}
		return "/home/swapos-job", nil
	}
	defer func() { lookupHome = old }()
	rules, err := Parse("f.yaml", []byte(doc(rule("ssh", "deny", "    match:\n      path: ['~/.ssh/**']\n"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(rules[0].paths) != 1 {
		t.Fatal("no path matcher")
	}
	re := rules[0].paths[0]
	if !re.MatchString("/home/swapos-job/.ssh/id_ed25519") {
		t.Error("~ must be the passwd home in job mode")
	}
	if re.MatchString("/tmp/attacker-home/.ssh/id_ed25519") {
		t.Error("~ followed $HOME in job mode")
	}
	// outside job mode $HOME is used as before
	JobUIDsFile = filepath.Join(t.TempDir(), "absent", "x")
	t.Setenv("HOME", "/home/dev")
	rules, err = Parse("f.yaml", []byte(doc(rule("ssh", "deny", "    match:\n      path: ['~/.ssh/**']\n"))))
	if err != nil {
		t.Fatal(err)
	}
	if !rules[0].paths[0].MatchString("/home/dev/.ssh/k") || strings.Contains(fmt.Sprint(rules[0].paths[0]), "swapos-job") {
		t.Error("non-job mode must keep $HOME")
	}
}
