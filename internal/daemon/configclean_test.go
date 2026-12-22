package daemon

import (
	"path/filepath"
	"testing"

	"github.com/swapos-dev/swapos/internal/policy"
)

// SWAPOS-83 L3: the per-job roots are cleaned when the config is resolved, so a
// trailing slash cannot make the recorded job HOME a path the policy hook refuses.
func TestResolveCleansTheJobRoots(t *testing.T) {
	c := Defaults()
	c.StateDir = t.TempDir()
	c.Socket = filepath.Join(c.StateDir, "s.sock")
	c.JobHomeRoot = "/var/lib/jobs/home/"
	c.JobStateDir = "/var/lib/jobs//state/./"
	c.JobHomeRegistry = "/run/x/job-home/"
	if err := c.resolve(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{c.JobHomeRoot, c.JobStateDir, c.JobHomeRegistry} {
		if p != filepath.Clean(p) {
			t.Errorf("%q is not clean", p)
		}
	}
	if c.JobHomeRoot != "/var/lib/jobs/home" || c.JobStateDir != "/var/lib/jobs/state" {
		t.Errorf("roots = %q %q", c.JobHomeRoot, c.JobStateDir)
	}
}

// Tests build their config from Defaults(): it must not name a system path, or a
// test that prepares job isolation as root would create it on the host.
func TestDefaultsNameNoRegistryDirectory(t *testing.T) {
	if got := Defaults().JobHomeRegistry; got != "" {
		t.Fatalf("Defaults().JobHomeRegistry = %q; it is set when the config is resolved", got)
	}
	c := Defaults()
	c.StateDir = t.TempDir()
	c.Socket = filepath.Join(c.StateDir, "s.sock")
	if err := c.resolve(); err != nil {
		t.Fatal(err)
	}
	if c.JobHomeRegistry != policy.JobHomeDir {
		t.Errorf("resolved registry = %q, want %q", c.JobHomeRegistry, policy.JobHomeDir)
	}
}
