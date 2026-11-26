package daemon

import (
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

var daemonEnviron = []string{
	"PATH=/usr/bin:/bin", "HOME=/root", "LANG=de_DE.UTF-8", "LC_ALL=C", "LC_TIME=en_GB", "TERM=xterm", "TZ=UTC",
	// daemon-only: none of these may reach a job
	"ANTHROPIC_API_KEY=sk-secret", "CLAUDE_CODE_OAUTH_TOKEN=tok", "CLAUDE_CONFIG_DIR=/root/.claude",
	"LD_PRELOAD=/evil.so", "LD_LIBRARY_PATH=/evil", "SSH_AUTH_SOCK=/agent", "HTTPS_PROXY=http://p", "GITHUB_TOKEN=gh",
	"SWAPOS_POLICY_PATH=/loose", "SWAPOS_SOCKET=/old.sock", "SWAPOS_STATE_DIR=/old", "SWAPOS_OUT_THRESHOLD=1", "SWAPOS_ACCOUNTS_FILE=/a",
	"NOTIFY_SOCKET=/run/systemd/notify", "INVOCATION_ID=x", "LCX=1", "LC_=bad",
}

func TestEnvAllowlistDropsDaemonOnlyVariables(t *testing.T) {
	c := &Config{StateDir: "/var/lib/swapos", Socket: "/run/swapos/swaposd.sock", JobSocket: "/run/swapos/job/job.sock", JobUser: "swapos-job"}
	got := envMap(allowlistEnv(c, daemonEnviron))
	want := map[string]string{
		"PATH": "/usr/bin:/bin", "LANG": "de_DE.UTF-8", "LC_ALL": "C", "LC_TIME": "en_GB", "TERM": "xterm", "TZ": "UTC",
		"DISABLE_AUTOUPDATER": "1", "SWAPOS_STATE_DIR": "/var/lib/swapos", "SWAPOS_SOCKET": "/run/swapos/job/job.sock",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("variable %s leaked into the job environment", k)
		}
	}
	if _, ok := got["HOME"]; ok {
		t.Error("with a job user HOME is the per-job one, set by the runtime, never the daemon's")
	}
}

func TestEnvAllowlistWithoutJobUserKeepsHome(t *testing.T) {
	c := &Config{StateDir: "/s", Socket: "/s/sock"}
	got := envMap(allowlistEnv(c, daemonEnviron))
	if got["HOME"] != "/root" {
		t.Errorf("HOME = %q, want the daemon's (jobs share its uid)", got["HOME"])
	}
	if _, ok := got["LD_PRELOAD"]; ok || got["ANTHROPIC_API_KEY"] != "" || got["SWAPOS_POLICY_PATH"] != "" {
		t.Errorf("the allowlist applies without job_user too: %v", got)
	}
}

func TestEnvAllowlistContextThresholdsAndPath(t *testing.T) {
	c := &Config{StateDir: "/s", Socket: "/s/sock", ContextSoft: 0.6, ContextHard: 0.85}
	got := envMap(allowlistEnv(c, []string{"SWAPOS_CONTEXT_SOFT=0.1", "SWAPOS_CONTEXT_HARD=0.2"}))
	if got["SWAPOS_CONTEXT_SOFT"] != "0.6" || got["SWAPOS_CONTEXT_HARD"] != "0.85" {
		t.Errorf("configured thresholds win: %v", got)
	}
	if got["PATH"] != defaultPath {
		t.Errorf("PATH = %q, want the default when the daemon has none", got["PATH"])
	}
	// Unconfigured: the daemon's own values are passed on, as before.
	c = &Config{StateDir: "/s", Socket: "/s/sock"}
	got = envMap(allowlistEnv(c, []string{"SWAPOS_CONTEXT_SOFT=0.1"}))
	if got["SWAPOS_CONTEXT_SOFT"] != "0.1" {
		t.Errorf("unconfigured threshold must pass through: %v", got)
	}
	if _, ok := got["SWAPOS_CONTEXT_HARD"]; ok {
		t.Error("an unset threshold must stay unset")
	}
}
