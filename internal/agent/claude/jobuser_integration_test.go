package claude

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/swapos-dev/swapos/internal/cgroup"
)

// TestIntegrationJobUserStart starts a real process as an unprivileged uid
// through `swapos __exec`, directly inside a real cgroup. It needs root, a
// delegated cgroup v2 directory and the Go toolchain, so it is skipped unless
// SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT are set (as the cgroup package's
// integration test).
func TestIntegrationJobUserStart(t *testing.T) {
	if os.Getenv("SWAPOS_CGROUP_TEST") != "1" || os.Getenv("SWAPOS_CGROUP_ROOT") == "" {
		t.Skip("set SWAPOS_CGROUP_TEST=1 and SWAPOS_CGROUP_ROOT to run")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	const uid, gid = 65534, 65534
	// The helper is exec'd after setuid, so the job uid must be able to reach it:
	// t.TempDir() sits below a 0700 directory, so use a world-searchable one.
	bin, err := os.MkdirTemp("", "swapos-itest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bin) })
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(bin, "swapos")
	build := exec.Command("go", "build", "-o", helper, "github.com/swapos-dev/swapos/cmd/swapos")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("cannot build the helper: %v\n%s", err, out)
	}
	g, err := (&cgroup.Manager{Root: os.Getenv("SWAPOS_CGROUP_ROOT")}).Create("itest-jobuser", cgroup.Limits{PidsMax: 64})
	if err != nil {
		t.Skipf("cgroup: %v", err)
	}
	defer func() { _ = g.Remove() }()
	dir, err := g.OpenDir()
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	out := filepath.Join(bin, "out")
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY, 0o600) // root-owned, passed as an fd
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	p, err := ExecStarter{}.Start(ProcSpec{
		Args:       []string{"/bin/sh", "-c", "id -u; id -G; grep NoNewPrivs /proc/self/status; cat /proc/self/cgroup"},
		Dir:        "/",
		Env:        []string{"PATH=/usr/bin:/bin"},
		Stdout:     f,
		Stderr:     f,
		CgroupDir:  dir,
		Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}},
		ExecHelper: helper,
	})
	if errors.Is(err, ErrNoCgroupFD) {
		t.Skipf("start: %v", err) // kernel without CLONE_INTO_CGROUP: refused, by design
	}
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !p.InCgroup() {
		t.Fatal("job-user process must start inside the cgroup")
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	got := string(b)
	for _, want := range []string{"65534\n", "65534\n", "NoNewPrivs:\t1", "itest-jobuser"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, " 0") {
		t.Errorf("supplementary groups must be cleared:\n%s", got)
	}
}
