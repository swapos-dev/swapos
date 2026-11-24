package daemon

import (
	"encoding/json"
	"errors"
)

type hookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookEntry struct {
	Matcher string    `json:"matcher"`
	Hooks   []hookCmd `json:"hooks"`
}

type settingsDoc struct {
	// DisableAllHooks is always written (false): a project or local settings
	// file in the job's directory must not switch the SwapOS hooks off.
	DisableAllHooks bool                   `json:"disableAllHooks"`
	Hooks           map[string][]hookEntry `json:"hooks"`
}

// Settings builds the inline JSON passed to `claude --settings` for every job:
// the SwapOS hooks (ADR-0009). It returns "" when no hook is enabled.
//
// `swapos hook posttooluse` runs both the output sandbox and the context guard,
// and the binary has no per-handler switch, so one PostToolUse entry serves both
// (the sandbox filters Bash itself).
func (c *Config) Settings() (string, error) {
	if err := c.checkHooks(); err != nil {
		return "", err
	}
	if !safeCmdRe.MatchString(c.SwaposBinary) {
		return "", errors.New("config: swapos_binary contains characters that are unsafe in a shell command")
	}
	entry := func(event string) []hookEntry {
		return []hookEntry{{Matcher: "*", Hooks: []hookCmd{{Type: "command", Command: c.SwaposBinary + " hook " + event}}}}
	}
	doc := settingsDoc{Hooks: map[string][]hookEntry{}}
	if c.Hooks.Policy {
		doc.Hooks["PreToolUse"] = entry("pretooluse")
	}
	if c.Hooks.Outstore || c.Hooks.Ctxguard {
		doc.Hooks["PostToolUse"] = entry("posttooluse")
	}
	if len(doc.Hooks) == 0 {
		return "", nil
	}
	b, err := json.Marshal(doc)
	return string(b), err
}

func (c *Config) checkHooks() error {
	if c.Hooks.Outstore != c.Hooks.Ctxguard {
		return errors.New("config: hooks.outstore and hooks.ctxguard run inside the same `swapos hook posttooluse` command and cannot be switched separately; set both to true or both to false")
	}
	return nil
}
