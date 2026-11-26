package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

const mountinfoHost = `22 28 0:21 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw
31 22 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:9 - cgroup2 cgroup2 rw,nsdelegate,memory_recursiveprot
40 22 0:30 / /sys/fs/cgroup/odd\040name rw - tmpfs tmpfs rw
`

func TestCgroupRelPath(t *testing.T) {
	for _, tc := range []struct{ name, root, mi, want string }{
		{"host mount", "/sys/fs/cgroup/swapos", mountinfoHost, "/swapos"},
		{"no mountinfo: the usual mount", "/sys/fs/cgroup/swapos", "", "/swapos"},
		{"the mount itself", "/sys/fs/cgroup", mountinfoHost, "/"},
		{"nested", "/sys/fs/cgroup/a/swapos", mountinfoHost, "/a/swapos"},
		{"mount with a root inside the hierarchy", "/mnt/cg/swapos",
			"50 40 0:26 /machine.slice/x /mnt/cg rw - cgroup2 cgroup2 rw", "/machine.slice/x/swapos"},
		{"v1 mounts are no help", "/sys/fs/cgroup/swapos",
			"31 22 0:26 / /sys/fs/cgroup ro - tmpfs tmpfs ro\n32 31 0:27 / /sys/fs/cgroup/cpu rw - cgroup cgroup rw,cpu", "/swapos"},
	} {
		if got := cgroupRelPath(tc.root, tc.mi); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := unescapeMount(`/a\040b\134c`); got != `/a b\c` {
		t.Errorf("unescape = %q", got)
	}
}

func TestEffectiveJobSocket(t *testing.T) {
	defer func(f func() int) { geteuid = f }(geteuid)

	geteuid = func() int { return 0 }
	c := &Config{Socket: api.DefaultSocket()}
	if got := c.EffectiveJobSocket(); got != "/run/swapos/job/job.sock" && os.Getuid() == 0 {
		t.Errorf("root default = %q", got)
	}
	c = &Config{Socket: "/tmp/x/s.sock"}
	if got := c.EffectiveJobSocket(); got != "/tmp/x/job/job.sock" {
		t.Errorf("root, custom admin socket = %q", got)
	}
	geteuid = func() int { return 1000 }
	if got := c.EffectiveJobSocket(); got != "/tmp/x/job/job.sock" {
		t.Errorf("non-root = %q: want job/job.sock beside the admin socket", got)
	}
	c.JobSocket = "/elsewhere/j.sock"
	if got := c.EffectiveJobSocket(); got != "/elsewhere/j.sock" {
		t.Errorf("explicit = %q", got)
	}
}

func TestJobSocketConfigValidation(t *testing.T) {
	defer func(f func() int) { geteuid = f }(geteuid)
	geteuid = func() int { return 0 }
	base := func() *Config {
		c := Defaults()
		c.StateDir, c.Socket, c.SessionStore, c.LogsDir, c.SwaposBinary = "/s", "/s/sock", "/s/sessions", "/s/logs", "/usr/bin/swapos"
		return &c
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("default: %v", err)
	}
	for name, mut := range map[string]func(*Config){
		"relative":          func(c *Config) { c.JobSocket = "job.sock" },
		"same as admin":     func(c *Config) { c.JobSocket = "/s/sock" },
		"shared dir w/ job": func(c *Config) { c.JobUser = "swapos-job"; c.JobSocket = "/s/job.sock" },
	} {
		c := base()
		mut(c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "job_socket") {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := base()
	c.JobSocket = "/s/other/job.sock"
	c.JobUser = "swapos-job"
	if err := c.Validate(); err != nil {
		t.Errorf("a separate directory: %v", err)
	}
}

func TestStripJobSocketEnv(t *testing.T) {
	got := stripJobSocketEnv([]string{"A=1", "SWAPOS_SOCKET=/evil", "SWAPOS_SOCKET_X=keep", "B=SWAPOS_SOCKET=2"})
	if strings.Join(got, " ") != "A=1 SWAPOS_SOCKET_X=keep B=SWAPOS_SOCKET=2" {
		t.Errorf("%v", got)
	}
	cs := toClaudeSpec(job.RunSpec{Dir: "/d", ExtraEnv: []string{"SWAPOS_SOCKET=/evil", "K=v"}})
	if len(cs.ExtraEnv) != 1 || cs.ExtraEnv[0] != "K=v" {
		t.Errorf("spec env = %v", cs.ExtraEnv)
	}
}

// The job socket of a running daemon: separate from the admin socket, health for
// every peer, nothing else without a job cgroup, and SWAPOS_SOCKET points at it.
func TestDaemonServesTheJobSocket(t *testing.T) {
	r := start(t, true, 0)
	js := r.cfg.EffectiveJobSocket()
	if js == r.cfg.Socket {
		t.Fatal("same socket")
	}
	fi, err := os.Lstat(js)
	if err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("job socket: %v %v", fi, err)
	}
	if fi, err := os.Lstat(filepath.Dir(js)); err != nil || fi.Mode().Perm()&0o007 != 0 {
		t.Errorf("job socket dir: %v %v", fi, err)
	}
	jc := api.NewClient(js)
	defer jc.Close()
	ctx := context.Background()
	if _, err := jc.Health(ctx); err != nil {
		t.Fatalf("health on the job socket: %v", err)
	}
	// cgroups are off in this rig: the caller is not identified, admin routes are 403.
	var se *api.StatusError
	for name, call := range map[string]func() error{
		"list":     func() error { _, err := jc.List(ctx); return err },
		"accounts": func() error { _, err := jc.Accounts(ctx); return err },
		"get":      func() error { _, err := jc.Get(ctx, "j1"); return err },
		"submit": func() error {
			_, err := jc.Submit(ctx, api.SubmitRequest{Spec: job.RunSpec{Dir: "/", Prompt: "x"}})
			return err
		},
	} {
		if err := call(); !errors.As(err, &se) || se.Status != http.StatusForbidden {
			t.Errorf("%s on the job socket without cgroups: %v, want 403", name, err)
		}
	}
	// The admin socket still has the admin routes.
	if _, err := r.client.List(ctx); err != nil {
		t.Errorf("admin list: %v", err)
	}
	// A job's SWAPOS_SOCKET is the job socket even if its spec says otherwise.
	_, err = r.client.Submit(ctx, api.SubmitRequest{ID: "envjob",
		Spec: job.RunSpec{Dir: t.TempDir(), Prompt: "-hello", ExtraEnv: []string{"SWAPOS_SOCKET=" + r.cfg.Socket}}})
	if err != nil {
		t.Fatal(err)
	}
	r.waitState(t, "envjob", "done")
	got, err := os.ReadFile(r.argsF)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "SWAPOS_SOCKET="+js+"\n") || strings.Contains(string(got), "SWAPOS_SOCKET="+r.cfg.Socket+"\n") {
		t.Errorf("job environment:\n%s", got)
	}
	// Shutdown removes both sockets.
	r.cancel()
	<-r.done
	for _, p := range []string{js, r.cfg.Socket} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still there after shutdown", p)
		}
	}
}
