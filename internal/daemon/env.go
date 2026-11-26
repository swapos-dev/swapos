package daemon

import (
	"fmt"
	"os"
	"strings"
)

// defaultPath is used when the daemon itself has no PATH.
const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// baseEnv is the environment of every agent process (ADR-0014 §3): an allowlist,
// not the daemon's own environment. It holds PATH (the daemon's), locale and
// terminal settings (LANG, LC_*, TERM, TZ), DISABLE_AUTOUPDATER=1, and the
// SWAPOS_* values the hooks and the agent's `swapos` calls need (socket, state
// dir, context thresholds). Other SWAPOS_* tunables of the daemon's environment
// (SWAPOS_POLICY_PATH, SWAPOS_OUT_*, …) are not passed on. Everything else
// the daemon was started with (tokens, proxies, LD_*, SSH agent sockets, …) stays
// out; a job that needs a variable gets it through its spec (extra_env).
//
// HOME is passed through only when jobs share the daemon's uid; with a job user
// the runtime sets the per-job HOME and SWAPOS_STATE_DIR itself (ADR-0014 §2).
// CLAUDE_CONFIG_DIR is always set by the runtime.
func baseEnv(c *Config) []string { return allowlistEnv(c, os.Environ()) }

func allowlistEnv(c *Config, environ []string) []string {
	have := map[string]string{}
	var lc []string // LC_* in the daemon's order
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case k == "PATH", k == "LANG", k == "TERM", k == "TZ", k == "HOME",
			k == "SWAPOS_CONTEXT_SOFT", k == "SWAPOS_CONTEXT_HARD":
			have[k] = v
		case strings.HasPrefix(k, "LC_") && len(k) > 3:
			lc = append(lc, kv)
		}
	}
	env := []string{"PATH=" + orDefault(have["PATH"], defaultPath)}
	for _, k := range []string{"LANG", "TERM", "TZ"} {
		if v, ok := have[k]; ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, lc...)
	if c.JobUser == "" {
		if v, ok := have["HOME"]; ok {
			env = append(env, "HOME="+v)
		}
	}
	env = append(env, "DISABLE_AUTOUPDATER=1", "SWAPOS_STATE_DIR="+c.StateDir, "SWAPOS_SOCKET="+c.EffectiveJobSocket())
	// The configured threshold wins; unconfigured, the daemon's own value (if any)
	// is passed on, as before.
	for _, t := range []struct {
		key string
		cfg float64
	}{{"SWAPOS_CONTEXT_SOFT", c.ContextSoft}, {"SWAPOS_CONTEXT_HARD", c.ContextHard}} {
		switch {
		case t.cfg > 0:
			env = append(env, fmt.Sprintf("%s=%g", t.key, t.cfg))
		case have[t.key] != "":
			env = append(env, t.key+"="+have[t.key])
		}
	}
	return env
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
