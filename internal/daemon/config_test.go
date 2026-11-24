package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "swaposd.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadMissingDefaultIsFine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.yaml"), false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tick != 30*time.Second || cfg.ClaudeBinary != "claude" {
		t.Errorf("defaults: %+v", cfg)
	}
	if !cfg.Hooks.Policy || !cfg.Hooks.Outstore || !cfg.Hooks.Ctxguard {
		t.Errorf("hooks default on: %+v", cfg.Hooks)
	}
	if os.Getuid() != 0 && cfg.StateDir != "/xdg/state/swapos" {
		t.Errorf("state_dir = %q", cfg.StateDir)
	}
	if cfg.SessionStore != filepath.Join(cfg.StateDir, "sessions") || cfg.LogsDir != filepath.Join(cfg.StateDir, "logs") {
		t.Errorf("derived dirs: %q %q", cfg.SessionStore, cfg.LogsDir)
	}
	if cfg.Socket == "" || cfg.SwaposBinary == "" || cfg.Account.Name != "" {
		t.Errorf("socket/binary/account: %+v", cfg)
	}
}

func TestLoadMissingExplicitIsError(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml"), true); err == nil {
		t.Fatal("want error for a missing explicit file")
	}
}

func TestLoadValuesAndPartialHooks(t *testing.T) {
	p := writeCfg(t, `
state_dir: /srv/sw
socket: /run/x/s.sock
tick: 5s
claude_binary: /opt/claude/bin/claude
swapos_binary: /usr/bin/swapos
account: {name: main, config_dir: /home/u/.claude}
stall_after: 15m
context_soft: 0.6
context_hard: 0.8
context_windows: {my-model: 123456}
hooks: {policy: false}
`)
	cfg, err := Load(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != "/srv/sw" || cfg.Tick != 5*time.Second || cfg.StallAfter != 15*time.Minute ||
		cfg.Account.Name != "main" || cfg.ContextWindows["my-model"] != 123456 || cfg.SessionStore != "/srv/sw/sessions" {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.Hooks.Policy || !cfg.Hooks.Outstore || !cfg.Hooks.Ctxguard {
		t.Errorf("unset hook keys keep their default: %+v", cfg.Hooks)
	}
	if sc := cfg.supervisorConfig(); sc.StallAfter != 15*time.Minute || sc.ContextSoft != 0.6 || sc.MaxRuntime != 4*time.Hour {
		t.Errorf("supervisor config = %+v", sc)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"unknown key":          "tikc: 5s\n",
		"bad yaml":             "tick: [\n",
		"bad duration":         "tick: soon\n",
		"zero tick":            "tick: 0s\n",
		"negative timer":       "stall_after: -1m\n",
		"relative state_dir":   "state_dir: rel/dir\n",
		"relative socket":      "socket: s.sock\n",
		"soft above one":       "context_soft: 1.5\n",
		"hard below soft":      "context_soft: 0.8\ncontext_hard: 0.5\n",
		"window zero":          "context_windows: {m: 0}\n",
		"account name only":    "account: {name: a}\n",
		"account dir only":     "account: {config_dir: /x}\n",
		"account bad name":     "account: {name: 'a/b', config_dir: /x}\n",
		"account relative dir": "account: {name: a, config_dir: x}\n",
		"empty claude binary":  "claude_binary: ''\n",
		"split post hooks":     "hooks: {ctxguard: false}\n",
		"swapos space":         "swapos_binary: '/opt/my tools/swapos'\n",
		"swapos semicolon":     "swapos_binary: '/bin/swapos;id'\n",
		"swapos env assign":    "swapos_binary: FOO=x\n",
		"swapos equals path":   "swapos_binary: /bin/a=b\n",
		"swapos leading dash":  "swapos_binary: -swapos\n",
		"swapos subshell":      "swapos_binary: '$(id)/swapos'\n",
		"swapos quote":         "swapos_binary: \"/bin/sw'apos\"\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeCfg(t, body), true); err == nil {
				t.Fatalf("want an error for %q", body)
			}
		})
	}
}

func TestLoadEmptyFileIsDefaults(t *testing.T) {
	if _, err := Load(writeCfg(t, ""), true); err != nil {
		t.Fatal(err)
	}
}

func TestCgroupRoot(t *testing.T) {
	c := &Config{CgroupRoot: CgroupOff}
	if c.ResolveCgroupRoot() != "" {
		t.Error("none disables cgroups")
	}
	c.CgroupRoot = "/sys/fs/cgroup/custom"
	if c.ResolveCgroupRoot() != "/sys/fs/cgroup/custom" {
		t.Error("explicit root is used as given")
	}
	cfg, err := Load(writeCfg(t, "cgroup_root: none\n"), true)
	if err != nil || cfg.CgroupRoot != CgroupOff {
		t.Fatalf("none must validate: %v", err)
	}
}

func TestEffectiveRoundTrips(t *testing.T) {
	cfg, err := Load(writeCfg(t, "tick: 7s\nswapos_binary: /usr/bin/swapos\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cfg.Effective()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "tick: 7s") || !strings.Contains(string(out), "# cgroup root in use:") {
		t.Errorf("effective config:\n%s", out)
	}
	if _, err := Load(writeCfg(t, string(out)), true); err != nil {
		t.Errorf("effective output must load again: %v", err)
	}
}
