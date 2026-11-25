// Package creds materialises per-account Claude Code config directories from a
// credential source and writes Claude Code's own token refreshes back to it.
//
// The Source interface is what OpenBao (ADR-0002, SWAPOS-35) will implement;
// FileSource is the on-disk default. Nothing here ever logs or returns file
// contents in an error.
package creds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Allowlisted file names: the Claude Code login and the account profile
// written next to it. Nothing else is ever read, written or synced.
const (
	CredentialsFile = ".credentials.json"
	ProfileFile     = ".claude.json"
)

// Size caps per file. The profile grows with the project history Claude Code
// keeps in it; the credentials file is tiny.
const (
	maxCredentialsSize = 64 << 10
	maxProfileSize     = 16 << 20
)

func maxSize(name string) int64 {
	if strings.TrimSuffix(name, prevSuffix) == CredentialsFile {
		return maxCredentialsSize
	}
	return maxProfileSize
}

var (
	// ErrBadAccount means the account name does not match the allowed pattern.
	ErrBadAccount = errors.New("creds: invalid account name")
	// ErrBadFile means a file name is not on the allowlist, or its content is
	// not acceptable (never includes the content).
	ErrBadFile = errors.New("creds: file not allowed")
	// ErrInsecure means a path has the wrong type, owner, mode or is a symlink.
	ErrInsecure = errors.New("creds: insecure path")
	// ErrTmpfs means the run directory is not on tmpfs although that is required.
	ErrTmpfs = errors.New("creds: run directory is not on tmpfs")
	// ErrIdentity means the run-dir profile names another account than the
	// source does, so nothing from the run dir is stored.
	ErrIdentity = errors.New("creds: run dir belongs to a different account identity")
	// ErrInUse means a job holds the account's run copy (Acquire without its
	// release yet), so it cannot be removed or discarded.
	ErrInUse = errors.New("creds: account run copy is in use")
)

// Files maps an allowlisted file name to its content.
type Files map[string][]byte

// Source stores the credentials of accounts. Implementations must be safe for
// concurrent use and must not retain the passed slices.
type Source interface {
	// Load returns the allowlisted files that exist for the account. An
	// account that does not exist wraps fs.ErrNotExist.
	Load(ctx context.Context, account string) (Files, error)
	// Store writes the given files (and only those) for the account.
	Store(ctx context.Context, account string, f Files) error
}

var accountRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidAccount reports whether name is usable as an account directory name.
func ValidAccount(name string) error {
	if !accountRe.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrBadAccount, name)
	}
	return nil
}

func allowed(name string) bool { return name == CredentialsFile || name == ProfileFile }

var allNames = []string{CredentialsFile, ProfileFile}

type credInfo struct {
	ok     bool
	expiry float64
	hasExp bool
}

// parseCredentials checks b for a JSON object with claudeAiOauth.accessToken
// (non-empty string) and reads claudeAiOauth.expiresAt when it is a number.
// Decoder errors are dropped on purpose: they can quote content.
func parseCredentials(b []byte) credInfo {
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		return credInfo{}
	}
	var v struct {
		O *struct {
			Access  *string         `json:"accessToken"`
			Expires json.RawMessage `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(b, &v) != nil || v.O == nil || v.O.Access == nil || *v.O.Access == "" {
		return credInfo{}
	}
	ci := credInfo{ok: true}
	if len(v.O.Expires) > 0 {
		var f float64
		if json.Unmarshal(v.O.Expires, &f) == nil {
			ci.expiry, ci.hasExp = f, true
		}
	}
	return ci
}

// newer reports whether the source credentials expire strictly later than the
// run-dir ones. Both must be valid and carry expiresAt; otherwise the run dir wins.
func newer(src, run []byte) bool {
	s, r := parseCredentials(src), parseCredentials(run)
	return s.ok && r.ok && s.hasExp && r.hasExp && s.expiry > r.expiry
}

// profileUUID returns oauthAccount.accountUuid of a profile, or "".
func profileUUID(b []byte) string {
	var v struct {
		Account json.RawMessage `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &v) != nil || len(v.Account) == 0 {
		return ""
	}
	var a struct {
		UUID string `json:"accountUuid"`
	}
	if json.Unmarshal(v.Account, &a) != nil {
		return ""
	}
	return a.UUID
}

// validateFile checks one allowlisted file's name, size and shape.
func validateFile(name string, data []byte) error {
	if !allowed(name) {
		return fmt.Errorf("%w: %q", ErrBadFile, name)
	}
	if int64(len(data)) > maxSize(name) {
		return fmt.Errorf("%w: %s is too large", ErrBadFile, name)
	}
	if name == CredentialsFile {
		if !parseCredentials(data).ok {
			return fmt.Errorf("%w: %s lacks claudeAiOauth.accessToken", ErrBadFile, name)
		}
		return nil
	}
	var m map[string]json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || json.Unmarshal(data, &m) != nil || m == nil {
		return fmt.Errorf("%w: %s is not a JSON object", ErrBadFile, name)
	}
	return nil
}

// checkFiles validates a Files value before it is stored anywhere.
func checkFiles(f Files) error {
	for _, name := range sortedNames(f) {
		if err := validateFile(name, f[name]); err != nil {
			return err
		}
	}
	return nil
}

// sortedNames returns the keys of f: allowlisted names in a fixed order, then
// any others (which checkFiles rejects).
func sortedNames(f Files) []string {
	var out []string
	for _, n := range allNames {
		if _, ok := f[n]; ok {
			out = append(out, n)
		}
	}
	for n := range f {
		if !allowed(n) {
			out = append(out, n)
		}
	}
	return out
}
