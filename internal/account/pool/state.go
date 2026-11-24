package pool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// StateFileName is the operator state file inside the daemon's state dir. It
// holds what `swapos account drain|set` changed at run time, so the user's
// accounts.yaml is never rewritten (it may be managed by hand or by config
// management).
const StateFileName = "accounts-state.json"

const (
	stateVersion = 1
	maxStateSize = 1 << 20
)

// accountState is the persisted per-account override.
type accountState struct {
	Drained bool `json:"drained,omitempty"`
	// ExpiresAt overrides accounts.yaml expires_at (RFC 3339, UTC).
	ExpiresAt string `json:"expires_at,omitempty"`
	// Relogin is set when the account's refresh token is dead (ADR-0013).
	Relogin *reloginState `json:"relogin_required,omitempty"`
}

// reloginState records that an account needs a new sign-in: when it was found
// out, and the SHA-256 of the refresh token that died (never the token). The
// mark is cleared when the source credentials carry another refresh token.
type reloginState struct {
	At          string `json:"at"` // RFC 3339, UTC
	Fingerprint string `json:"fingerprint,omitempty"`
}

func (a accountState) empty() bool { return !a.Drained && a.ExpiresAt == "" && a.Relogin == nil }

type stateFile struct {
	Version  int                     `json:"version"`
	Accounts map[string]accountState `json:"accounts"`
}

// loadState reads the state file. A missing file is an empty state. A file that
// is not a regular owner-only file, is too large or is not valid JSON is an
// error: silently dropping a drain would put a drained account back to work.
func loadState(path string) (map[string]accountState, error) {
	// Open without following a symlink (and without waiting on a FIFO), then
	// judge the open file, not the path: nothing can be swapped in between.
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow|noBlock, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]accountState{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pool: state file %s is not readable (a symlink is refused): %w", path, unwrapPath(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("pool: state file: %w", unwrapPath(err))
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("pool: state file %s is not a regular file", path)
	}
	if fi.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("pool: state file %s must be mode 0600, is %04o", path, fi.Mode().Perm())
	}
	if !ownedByEuid(fi) {
		return nil, fmt.Errorf("pool: state file %s is not owned by the daemon's user", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxStateSize+1))
	if err != nil {
		return nil, fmt.Errorf("pool: state file: %w", err)
	}
	if len(b) > maxStateSize {
		return nil, fmt.Errorf("pool: state file %s is larger than %d bytes", path, maxStateSize)
	}
	var sf stateFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, fmt.Errorf("pool: state file %s: %w", path, err)
	}
	if sf.Version != stateVersion {
		return nil, fmt.Errorf("pool: state file %s has version %d, want %d", path, sf.Version, stateVersion)
	}
	for name, st := range sf.Accounts {
		if st.ExpiresAt != "" {
			if _, err := time.Parse(time.RFC3339, st.ExpiresAt); err != nil {
				return nil, fmt.Errorf("pool: state file %s: account %q: bad expires_at", path, name)
			}
		}
		if st.Relogin != nil {
			if _, err := time.Parse(time.RFC3339, st.Relogin.At); err != nil {
				return nil, fmt.Errorf("pool: state file %s: account %q: bad relogin_required.at", path, name)
			}
		}
	}
	if sf.Accounts == nil {
		sf.Accounts = map[string]accountState{}
	}
	return sf.Accounts, nil
}

// unwrapPath drops the path from an *fs.PathError so messages carry the cause only.
func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// saveState writes the state atomically: temp file (0600) in the same
// directory, fsync, rename, fsync of the directory.
func saveState(path string, accts map[string]accountState) error {
	sf := stateFile{Version: stateVersion, Accounts: map[string]accountState{}}
	for n, st := range accts {
		if !st.empty() {
			sf.Accounts[n] = st
		}
	}
	b, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".accounts-state-*")
	if err != nil {
		return fmt.Errorf("pool: write state: %w", err)
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("pool: write state: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := tmp.Write(b); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("pool: write state: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return fmt.Errorf("pool: write state: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
