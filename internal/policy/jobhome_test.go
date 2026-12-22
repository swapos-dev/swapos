//go:build unix

package policy

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// SWAPOS-75 a: in job mode "~" is the job's HOME as the daemon recorded it, found
// through the process's cgroup, not the passwd home of the job user and not $HOME.

type jobHomeEnv struct {
	registry string
	cgroup   string
}

func newJobHomeEnv(t *testing.T) *jobHomeEnv {
	t.Helper()
	fakeEUID(t, 4242)
	markerEnv(t, "4242\n", 0o644)
	t.Setenv(EnvJobID, "")
	t.Setenv("HOME", "/tmp/attacker-home")
	oldLookup := lookupHome
	lookupHome = func(int) (string, error) { return "/home/swapos-job", nil }
	t.Cleanup(func() { lookupHome = oldLookup })

	base := t.TempDir()
	e := &jobHomeEnv{registry: filepath.Join(base, "job-home"), cgroup: filepath.Join(base, "cgroup")}
	if err := os.Mkdir(e.registry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.registry, 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir, oldCg := JobHomeDir, procCgroupFile
	JobHomeDir, procCgroupFile = e.registry, e.cgroup
	t.Cleanup(func() { JobHomeDir, procCgroupFile = oldDir, oldCg })
	e.setCgroup(t, "0::/swapos/job-abc\n")
	e.record(t, "job-abc", "/var/lib/swapos/job-home/job-abc\n", 0o644)
	return e
}

func (e *jobHomeEnv) setCgroup(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(e.cgroup, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *jobHomeEnv) record(t *testing.T, id, home string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(e.registry, id)
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(home), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// expands returns what "~/.ssh/key" matches against.
func expands(t *testing.T, path string) bool {
	t.Helper()
	rules, err := Parse("f.yaml", []byte(doc(rule("ssh", "deny", "    match:\n      path: ['~/.ssh/**']\n"))))
	if err != nil {
		t.Fatal(err)
	}
	return rules[0].paths[0].MatchString(path)
}

func TestJobModeTildeIsTheRecordedJobHome(t *testing.T) {
	newJobHomeEnv(t)
	if !expands(t, "/var/lib/swapos/job-home/job-abc/.ssh/id_ed25519") {
		t.Error("~ must be the job's HOME from the registry")
	}
	if expands(t, "/home/swapos-job/.ssh/id_ed25519") {
		t.Error("~ still the passwd home")
	}
	if expands(t, "/tmp/attacker-home/.ssh/id_ed25519") {
		t.Error("~ followed $HOME")
	}
}

// The job cannot choose which entry is read: not by $SWAPOS_JOB_ID, not by $HOME.
func TestJobHomeIgnoresTheJobsEnvironment(t *testing.T) {
	e := newJobHomeEnv(t)
	e.record(t, "job-other", "/somewhere/else\n", 0o644)
	t.Setenv(EnvJobID, "job-other")
	t.Setenv("HOME", "/somewhere/else")
	if !expands(t, "/var/lib/swapos/job-home/job-abc/.ssh/k") {
		t.Error("the environment moved the job HOME")
	}
	if expands(t, "/somewhere/else/.ssh/k") {
		t.Error("the environment's job id was followed")
	}
}

// SWAPOS-83 L3: a job id from the cgroup but no record is logged, once; the
// fallback stays as documented.
func TestMissingJobHomeRecordIsReportedOnce(t *testing.T) {
	e := newJobHomeEnv(t)
	var got []string
	oldWarn := warnNoJobHome
	warnNoJobHome = func(id string) { got = append(got, id) }
	noRecordOnce = sync.Once{}
	t.Cleanup(func() { warnNoJobHome = oldWarn; noRecordOnce = sync.Once{} })

	expands(t, "/x") // a record exists: silent
	if len(got) != 0 {
		t.Fatalf("reported with a record: %v", got)
	}
	e.setCgroup(t, "0::/swapos/job-none\n")
	if !expands(t, "/home/swapos-job/.ssh/k") { // the passwd home, as documented
		t.Error("no fallback to the passwd home")
	}
	expands(t, "/x")
	if len(got) != 1 || got[0] != "job-none" {
		t.Fatalf("reports = %v, want one for job-none", got)
	}
	// not a job's cgroup at all: nothing to report
	noRecordOnce = sync.Once{}
	got = nil
	e.setCgroup(t, "0::/\n")
	expands(t, "/x")
	if len(got) != 0 {
		t.Fatalf("reported without a job id: %v", got)
	}
}

// Anything but a trusted, well-formed record falls back to the passwd home, never
// to the environment.
func TestJobHomeFallsBackToThePasswdHome(t *testing.T) {
	cases := map[string]func(t *testing.T, e *jobHomeEnv){
		"no cgroup line":        func(t *testing.T, e *jobHomeEnv) { e.setCgroup(t, "1:name=x:/a\n") },
		"cgroup of the root":    func(t *testing.T, e *jobHomeEnv) { e.setCgroup(t, "0::/\n") },
		"id with a traversal":   func(t *testing.T, e *jobHomeEnv) { e.setCgroup(t, "0::/swapos/..\n") },
		"no record for the job": func(t *testing.T, e *jobHomeEnv) { e.setCgroup(t, "0::/swapos/job-none\n") },
		"record writable by others": func(t *testing.T, e *jobHomeEnv) {
			e.record(t, "job-abc", "/var/lib/swapos/job-home/job-abc\n", 0o666)
		},
		"record is a relative path": func(t *testing.T, e *jobHomeEnv) { e.record(t, "job-abc", "job-home/job-abc\n", 0o644) },
		"record is not clean":       func(t *testing.T, e *jobHomeEnv) { e.record(t, "job-abc", "/a/../b\n", 0o644) },
		"record is empty":           func(t *testing.T, e *jobHomeEnv) { e.record(t, "job-abc", "\n", 0o644) },
		"record is a symlink": func(t *testing.T, e *jobHomeEnv) {
			target := filepath.Join(filepath.Dir(e.registry), "target")
			if err := os.WriteFile(target, []byte("/evil\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(e.registry, "job-abc"))
			if err := os.Symlink(target, filepath.Join(e.registry, "job-abc")); err != nil {
				t.Fatal(err)
			}
		},
		"registry writable by others": func(t *testing.T, e *jobHomeEnv) {
			if err := os.Chmod(e.registry, 0o777); err != nil {
				t.Fatal(err)
			}
		},
		"record too long": func(t *testing.T, e *jobHomeEnv) {
			long := make([]byte, maxJobHomeFile+10)
			for i := range long {
				long[i] = 'a'
			}
			e.record(t, "job-abc", "/"+string(long), 0o644)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newJobHomeEnv(t)
			mutate(t, e)
			if !expands(t, "/home/swapos-job/.ssh/k") {
				t.Error("no fallback to the passwd home")
			}
			if expands(t, "/var/lib/swapos/job-home/job-abc/.ssh/k") || expands(t, "/evil/.ssh/k") {
				t.Error("an untrusted record was used")
			}
		})
	}
}

func TestRegistryIsIgnoredOutsideJobMode(t *testing.T) {
	newJobHomeEnv(t)
	JobUIDsFile = filepath.Join(t.TempDir(), "absent", "job-uids") // no /etc/swapos either
	t.Setenv(EnvJobID, "")
	t.Setenv("HOME", "/home/dev")
	if !expands(t, "/home/dev/.ssh/k") {
		t.Error("outside job mode ~ must stay $HOME")
	}
}

func TestJobIDFromCgroup(t *testing.T) {
	e := newJobHomeEnv(t)
	for line, want := range map[string]string{
		"0::/swapos/job-abc\n":                   "job-abc",
		"0::/job-abc\n":                          "job-abc",
		"12:cpu:/x\n0::/a/b/job_1.2\n":           "job_1.2",
		"0::/swapos/job-abc (deleted)\n":         "",
		"0::/\n":                                 "",
		"":                                       "",
		"0::/swapos/-bad\n":                      "",
		"1:name=systemd:/swapos/job-abc\n":       "",
		"0::" + string(make([]byte, 100)) + "\n": "",
		"0::/swapos/" + string([]byte{0xff, 0xfe}) + "\n": "",
	} {
		e.setCgroup(t, line)
		if got := jobIDFromCgroup(); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}
