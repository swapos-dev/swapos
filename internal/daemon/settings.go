package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
)

type hookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookEntry struct {
	Matcher string    `json:"matcher,omitempty"`
	Hooks   []hookCmd `json:"hooks"`
}

type settingsDoc struct {
	// DisableAllHooks is always written (false): a project or local settings
	// file in the job's directory must not switch the SwapOS hooks off.
	DisableAllHooks bool                   `json:"disableAllHooks"`
	Hooks           map[string][]hookEntry `json:"hooks"`
}

// managedDoc is the content of the managed settings file (ADR-0010).
type managedDoc struct {
	AllowManagedHooksOnly bool                   `json:"allowManagedHooksOnly"`
	DisableAllHooks       bool                   `json:"disableAllHooks"`
	Hooks                 map[string][]hookEntry `json:"hooks"`
}

// Settings builds the inline JSON passed to `claude --settings` for every job:
// the SwapOS hooks (ADR-0009). It returns "" when no hook is enabled.
//
// `swapos hook posttooluse` runs both the output sandbox and the context guard,
// and the binary has no per-handler switch, so one PostToolUse entry serves both
// (the sandbox filters Bash itself).
//
// With hooks.delivery "managed" it returns "": the hooks come from the managed
// settings file instead (ADR-0010) and are not passed twice.
func (c *Config) Settings() (string, error) {
	if c.Hooks.Delivery == DeliveryManaged {
		return "", c.checkHooks()
	}
	hooks, err := c.hookTable()
	if err != nil || hooks == nil {
		return "", err
	}
	b, err := json.Marshal(settingsDoc{Hooks: hooks})
	return string(b), err
}

type mcpDoc struct {
	Servers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// mcpServerName is the name of the job tools server in a job: Claude Code calls
// its tools mcp__swapos__<tool>.
const mcpServerName = "swapos"

// jobReadTools are pre-approved in every job that gets the job tools: through
// the job socket they reach the caller's own tree only. job_submit is not among
// them; a job may use it only when its allowed_tools lists it.
var jobReadTools = []string{
	"mcp__" + mcpServerName + "__job_status",
	"mcp__" + mcpServerName + "__job_wait",
	"mcp__" + mcpServerName + "__job_events",
}

// managedMCPFile is where Claude Code reads the managed MCP configuration on
// Linux. While it exists Claude Code exits at start when given --mcp-config. A
// variable for tests.
var managedMCPFile = "/etc/claude-code/managed-mcp.json"

// MCPConfig builds the inline JSON passed to `claude --mcp-config` for every
// job: the job tools as a stdio server pointed at the job socket (ADR-0015). It
// does not depend on hooks.delivery. It returns "" when mcp.job_tools is off,
// and when it is unset and a managed MCP file exists; with an explicit true that
// file is an error.
func (c *Config) MCPConfig() (string, error) {
	if !c.jobToolsOn() {
		return "", nil
	}
	// Anything but "there is no such file" counts as present: passing the flag
	// beside such a file would fail every job.
	_, err := os.Lstat(managedMCPFile)
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		if c.MCP.JobTools != nil {
			return "", fmt.Errorf("config: mcp.job_tools is true but a managed MCP configuration is deployed at %s: "+
				"Claude Code refuses --mcp-config beside it, so every job would fail; "+
				"set mcp.job_tools to false (or remove the setting) or remove that file", managedMCPFile)
		}
		return "", nil
	}
	bin, err := c.swaposPath()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(mcpDoc{Servers: map[string]mcpServer{mcpServerName: {
		Type: "stdio", Command: bin, Args: []string{"mcp"},
		Env: map[string]string{"SWAPOS_SOCKET": c.EffectiveJobSocket()},
	}}})
	return string(b), err
}

// swaposPath is the absolute path of swapos_binary. The hook and MCP commands
// run in the job's directory and environment, so a relative value is resolved
// here, by the daemon, and never passed on. With job_user it resolves exactly as
// the binary that prepareJobIsolation checks.
func (c *Config) swaposPath() (string, error) {
	bin := c.SwaposBinary
	switch {
	case filepath.IsAbs(bin):
		return filepath.Clean(bin), nil
	case c.JobUser != "":
		return absBinary("swapos_binary", bin)
	}
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("config: swapos_binary %q: %w", bin, err)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("config: swapos_binary %q resolves to the relative path %q; set an absolute path", bin, p)
	}
	return p, nil
}

// ManagedSettingsJSON renders the managed settings file the image installs:
// the same hooks as Settings, plus allowManagedHooksOnly (ADR-0010).
func (c *Config) ManagedSettingsJSON() (string, error) {
	hooks, err := c.hookTable()
	if err != nil {
		return "", err
	}
	if hooks == nil {
		return "", errors.New("config: no hook is enabled, so there is nothing to put in a managed settings file")
	}
	b, err := json.MarshalIndent(managedDoc{AllowManagedHooksOnly: true, Hooks: hooks}, "", "  ")
	return string(b), err
}

// hookTable is the hooks section shared by both delivery modes; nil when no
// hook is enabled.
func (c *Config) hookTable() (map[string][]hookEntry, error) {
	if err := c.checkHooks(); err != nil {
		return nil, err
	}
	if !safeCmdRe.MatchString(c.SwaposBinary) {
		return nil, errors.New("config: swapos_binary contains characters that are unsafe in a shell command")
	}
	if !c.Hooks.Policy && !c.Hooks.Outstore && !c.Hooks.Ctxguard && !c.Hooks.Notify {
		return nil, nil
	}
	bin, err := c.swaposPath()
	if err != nil {
		return nil, err
	}
	if !safeCmdRe.MatchString(bin) {
		return nil, fmt.Errorf("config: swapos_binary resolves to %q, which contains characters that are unsafe in a shell command", bin)
	}
	entry := func(event string) []hookEntry {
		return []hookEntry{{Matcher: "*", Hooks: []hookCmd{{Type: "command", Command: bin + " hook " + event}}}}
	}
	hooks := map[string][]hookEntry{}
	if c.Hooks.Policy {
		hooks["PreToolUse"] = entry("pretooluse")
	}
	if c.Hooks.Outstore || c.Hooks.Ctxguard {
		hooks["PostToolUse"] = entry("posttooluse")
	}
	if c.Hooks.Notify {
		e := entry("userpromptsubmit")
		e[0].Matcher = "" // UserPromptSubmit takes no matcher
		hooks["UserPromptSubmit"] = e
	}
	return hooks, nil
}

// VerifyManaged checks the managed settings file when hooks.delivery is
// "managed" and does nothing otherwise. A job must never run without the
// hooks, so a missing, writable or stale file stops the daemon (ADR-0010).
func (c *Config) VerifyManaged() error {
	if c.Hooks.Delivery != DeliveryManaged {
		return nil
	}
	return c.verifyManaged(0)
}

func (c *Config) verifyManaged(wantUID uint32) error {
	want, err := c.hookTable()
	if err != nil {
		return err
	}
	if want == nil {
		return errors.New("config: hooks.delivery is managed but no hook is enabled")
	}
	path := c.ManagedSettings
	// os.Stat follows a symlink: it is the file Claude Code reads that counts.
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("managed settings %s: %w (hooks.delivery is managed; the image installs this file)", path, err)
	}
	// The link itself counts too: whoever can write its directory can repoint it.
	for _, p := range []string{real, filepath.Dir(real), filepath.Dir(path)} {
		if err := checkRootOwned(p, wantUID); err != nil {
			return fmt.Errorf("managed settings %s: %w", path, err)
		}
	}
	b, err := os.ReadFile(real)
	if err != nil {
		return fmt.Errorf("managed settings %s: %w", path, err)
	}
	var got managedDoc
	if err := json.Unmarshal(b, &got); err != nil {
		return fmt.Errorf("managed settings %s: %w", path, err)
	}
	if !got.AllowManagedHooksOnly {
		return fmt.Errorf("managed settings %s: allowManagedHooksOnly is not true", path)
	}
	if got.DisableAllHooks {
		return fmt.Errorf("managed settings %s: disableAllHooks is true", path)
	}
	if !reflect.DeepEqual(got.Hooks, want) {
		return fmt.Errorf("managed settings %s: hooks differ from the configured hooks; rebuild the image or run swaposd --print-managed-settings", path)
	}
	return nil
}

func (c *Config) checkHooks() error {
	if c.Hooks.Outstore != c.Hooks.Ctxguard {
		return errors.New("config: hooks.outstore and hooks.ctxguard run inside the same `swapos hook posttooluse` command and cannot be switched separately; set both to true or both to false")
	}
	return nil
}
