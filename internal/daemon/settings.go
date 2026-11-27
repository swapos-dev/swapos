package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	entry := func(event string) []hookEntry {
		return []hookEntry{{Matcher: "*", Hooks: []hookCmd{{Type: "command", Command: c.SwaposBinary + " hook " + event}}}}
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
	if len(hooks) == 0 {
		return nil, nil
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
