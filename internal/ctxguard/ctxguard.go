// Package ctxguard is the soft half of the context guard (ARCHITECTURE §6.4):
// a PostToolUse handler that tells the agent, once per threshold, to write a
// handoff file before SwapOS moves it to a fresh session. The hard half (the
// move itself) lives in internal/supervisor and internal/agent/claude.
package ctxguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/hook"
)

// Default thresholds, as fractions of the model's context window.
const (
	DefaultSoft = 0.70
	DefaultHard = 0.90
)

// Register adds the PostToolUse handler to the hook registry.
func Register() {
	hook.Register(hook.EventPostToolUse, "ctxguard", Handle)
}

var sessionRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

// now is replaceable in tests.
var now = time.Now

func fraction(env string, def float64) float64 {
	if f, err := strconv.ParseFloat(os.Getenv(env), 64); err == nil && f > 0 && f <= 1 {
		return f
	}
	return def
}

// Thresholds returns the soft and hard fractions (SWAPOS_CONTEXT_SOFT / _HARD).
// A hard value below soft is raised to soft.
func Thresholds() (soft, hard float64) {
	soft = fraction("SWAPOS_CONTEXT_SOFT", DefaultSoft)
	hard = fraction("SWAPOS_CONTEXT_HARD", DefaultHard)
	if hard < soft {
		hard = soft
	}
	return soft, hard
}

// StateDir returns the SwapOS state directory: $SWAPOS_STATE_DIR, else
// $XDG_STATE_HOME/swapos, else ~/.local/state/swapos (same rule as outstore).
func StateDir() (string, error) {
	if d := os.Getenv("SWAPOS_STATE_DIR"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "swapos"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "swapos"), nil
}

// HandoffPath returns where a session's agent-written handoff lives:
// <stateDir>/handoff/<session>.md. The session id is validated first.
func HandoffPath(stateDir, sessionID string) (string, error) {
	if !sessionRe.MatchString(sessionID) {
		return "", fmt.Errorf("ctxguard: invalid session id %q", sessionID)
	}
	return filepath.Join(stateDir, "handoff", sessionID+".md"), nil
}

type warned struct {
	SoftAt string `json:"soft_at,omitempty"`
	HardAt string `json:"hard_at,omitempty"`
}

func statePath(stateDir, sessionID string) string {
	return filepath.Join(stateDir, "ctxguard", sessionID+".json")
}

func loadWarned(path string) warned {
	var w warned
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &w) // a corrupt file means "not warned yet"
	}
	return w
}

// saveWarned writes the state file atomically with mode 0600.
func saveWarned(path string, w warned) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Handle implements the soft-threshold warning. It returns an AdditionalContext
// at most once per level and session; every failure is returned as an error,
// which the hook protocol turns into a note (ADR-0009 §5), never a block.
func Handle(_ context.Context, in *hook.Input) (*hook.Output, error) {
	if in.TranscriptPath == "" || in.AgentID != "" || !sessionRe.MatchString(in.SessionID) {
		return nil, nil // no transcript, a sub-agent's own hook, or an id unsafe for paths
	}
	u, err := claude.ContextUsage(in.TranscriptPath, claude.DefaultWindows())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	soft, hard := Thresholds()
	ratio := u.Ratio()
	if ratio < soft {
		return nil, nil
	}

	stateDir, err := StateDir()
	if err != nil {
		return nil, err
	}
	sp := statePath(stateDir, in.SessionID)
	w := loadWarned(sp)
	isHard := ratio >= hard
	if (isHard && w.HardAt != "") || (!isHard && w.SoftAt != "") {
		return nil, nil
	}
	hp, err := HandoffPath(stateDir, in.SessionID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(hp), 0o700); err != nil {
		return nil, err
	}
	stamp := now().UTC().Format(time.RFC3339)
	if isHard {
		w.HardAt = stamp
	}
	if w.SoftAt == "" {
		w.SoftAt = stamp
	}
	if err := saveWarned(sp, w); err != nil {
		return nil, err
	}

	pct := int(ratio * 100)
	if isHard {
		return &hook.Output{AdditionalContext: fmt.Sprintf(
			"SwapOS context guard: this session's context is %d%% full (%d of %d tokens), past the hard limit. "+
				"Write the handoff to %s now, with the sections Goal, Done, In progress, Next steps, Open questions, Files touched "+
				"(under 60 lines), and start no new work. SwapOS is about to move you to a fresh session.",
			pct, u.Tokens, u.Window, hp)}, nil
	}
	return &hook.Output{AdditionalContext: fmt.Sprintf(
		"SwapOS context guard: this session's context is %d%% full (%d of %d tokens). "+
			"Finish the current step, then write a handoff to %s with the sections Goal, Done, In progress, Next steps, "+
			"Open questions, Files touched. Keep it under 60 lines. Then continue; SwapOS will move you to a fresh session at %d%%.",
		pct, u.Tokens, u.Window, hp, int(hard*100))}, nil
}
