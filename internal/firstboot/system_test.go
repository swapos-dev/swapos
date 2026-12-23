//go:build linux

package firstboot

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// testSystem is a system rooted in a temporary directory. The expected owner is
// the user running the tests, so no test needs root. Nothing is executed and no
// owner is changed.
func testSystem(t *testing.T) *system {
	t.Helper()
	root := t.TempDir()
	p := func(name string) string { return filepath.Join(root, name) }
	s := &system{
		dataDir:      p("data"),
		passwd:       p("etc/passwd"),
		group:        p("etc/group"),
		shadow:       p("etc/shadow"),
		mountinfo:    p("proc/mountinfo"),
		swaps:        p("proc/swaps"),
		sysBlock:     p("sys/block"),
		sysDevBlock:  p("sys/dev/block"),
		devDir:       p("dev"),
		homeBase:     p("home"),
		doasDir:      p("etc/doas.d"),
		accountsFile: p("etc/swapos/accounts.yaml"),
		ownerUID:     os.Getuid(),
		ownerGID:     os.Getgid(),
		run: func(_ context.Context, _ []byte, argv ...string) ([]byte, int, error) {
			t.Fatalf("unexpected command %q", argv)
			return nil, -1, nil
		},
		openDisk: func(path, _ string) (blockDevice, error) { return os.Open(path) },
		chown:    func(*os.File, int, int) error { return nil },
		fileOwner: func(fi fs.FileInfo) (int, bool) {
			return statOwner(fi)
		},
	}
	for _, d := range []string{s.dataDir, s.sysBlock, s.sysDevBlock, s.devDir, s.homeBase, s.doasDir, p("proc")} {
		mkdir(t, d, 0o755)
	}
	return s
}

func mkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // whatever the umask is
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	mkdir(t, filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
