package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	acct "github.com/swapos-dev/swapos/internal/account"
	"golang.org/x/sys/unix"
)

// The saved account policy (ADR-0017, addendum). <data volume>/config/accounts.yaml
// is the persistent copy of /etc/swapos/accounts.yaml, which swaposd reads and
// which is rebuilt empty at every boot (ADR-0016). It has the same trust as
// admin.json and is loaded with the same strict rules.

const (
	policyFileName = "accounts.yaml"
	maxPolicyBytes = 64 << 10
	policyFileMode = 0o644 // as the other files in /etc/swapos; it holds no credentials
)

// policyOutcome is what the install step did.
type policyOutcome int

const (
	policyNone      policyOutcome = iota // no saved policy
	policyInstalled                      // written to /etc
	policyKept                           // /etc already had one (user-data wins)
)

// checkedDataVolume checks that the data volume is mounted and is the only one
// it can be.
func (s *system) checkedDataVolume(ctx context.Context) error {
	m, mounted, err := s.dataVolume()
	if err != nil {
		return err
	}
	if !mounted {
		return errNoDataVolume
	}
	return s.checkDataDevice(ctx, m)
}

// quoted matches the values that a YAML or validation error can quote: in
// backquotes, double quotes (Go %q) or single quotes.
var quoted = regexp.MustCompile("`[^`]*`|\"(?:[^\"\\\\]|\\\\.)*\"|'[^']*'")

// policyReason is a parse error that is safe to show: it never quotes a value of
// the file, and it is short.
func policyReason(err error) string {
	msg := err.Error()
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	// yaml.v3 names an unknown field without quotes: drop that part.
	if i := strings.Index(msg, "field "); i >= 0 && strings.Contains(msg[i:], " not found in type ") {
		msg = msg[:i] + "unknown field"
	}
	msg = quoted.ReplaceAllString(msg, "...")
	if len(msg) > 200 {
		cut := 200
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	return msg
}

// installSavedPolicy copies the saved policy to /etc/swapos/accounts.yaml. It is
// independent of the admin: it neither needs one nor changes it. No saved file is
// not an error; a rejected one is, and nothing is written then. n is the number
// of accounts of the policy.
func (s *system) installSavedPolicy(ctx context.Context) (out policyOutcome, n int, err error) {
	fail := func(format string, a ...any) (policyOutcome, int, error) {
		return policyNone, 0, fmt.Errorf("the account policy was not installed: "+format, a...)
	}
	if err := s.checkedDataVolume(ctx); err != nil {
		if errors.Is(err, errNoDataVolume) {
			return policyNone, 0, nil
		}
		return fail("%v", err)
	}
	raw, err := s.readConfigFile(policyFileName, maxPolicyBytes)
	if errors.Is(err, errNotConfigured) {
		return policyNone, 0, nil
	}
	if err != nil {
		return fail("%v", err)
	}
	cfg, err := acct.ParseConfig(raw)
	if err != nil {
		return fail("%s is not a valid account policy: %s", filepath.Join(s.dataDir, configDirName, policyFileName), policyReason(err))
	}
	out, err = s.installPolicyBytes(raw)
	if err != nil {
		return fail("%v", err)
	}
	return out, len(cfg.Accounts), nil
}

// installPolicyBytes writes validated policy content to the accounts file unless
// one is there. /etc is fresh at every boot, so an existing file came from this
// boot's user-data (or from the operator since) and wins.
func (s *system) installPolicyBytes(raw []byte) (policyOutcome, error) {
	if kept, err := s.policyProvided(); err != nil || kept {
		return policyKept, err
	}
	parent := filepath.Dir(s.accountsFile)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return policyNone, err
	}
	dir, err := s.openRootOnlyDir(parent)
	if err != nil {
		return policyNone, err
	}
	defer dir.Close()
	return s.writeNewPolicy(dir, raw)
}

// writeNewPolicy writes the accounts file in dir and never replaces a file that
// appeared since the check: user-data still wins, but only with a regular file,
// as in policyProvided.
func (s *system) writeNewPolicy(dir *os.File, raw []byte) (policyOutcome, error) {
	err := s.writeNew(dir, filepath.Base(s.accountsFile), raw, s.ownerUID, s.ownerGID, policyFileMode)
	if errors.Is(err, fs.ErrExist) {
		if _, err := s.policyProvided(); err != nil {
			return policyNone, err
		}
		return policyKept, nil
	}
	if err != nil {
		return policyNone, err
	}
	return policyInstalled, nil
}

// policyProvided reports whether the accounts file is already there. Only a
// regular file counts as one provided at boot; anything else (a symlink, a
// directory) is an error, as the daemon could not use it either.
func (s *system) policyProvided() (bool, error) {
	fi, err := os.Lstat(s.accountsFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !fi.Mode().IsRegular():
		return false, fmt.Errorf("%s exists but is not a regular file", s.accountsFile)
	}
	return true, nil
}

// minimalPolicy is the smallest valid accounts.yaml for one account: pooling
// stays off and the account is the default (docs/accounts.md).
func minimalPolicy(name string) []byte {
	return []byte("# written by swapos init (docs/accounts.md)\naccounts:\n  - name: " + name + "\n    kind: subscription\n")
}

// saveMinimalPolicy writes <data volume>/config/accounts.yaml (0600) for one
// account unless the file exists, whatever it is. exists is true then and
// nothing was written.
func (s *system) saveMinimalPolicy(name string) (exists bool, err error) {
	raw := minimalPolicy(name)
	if _, err := acct.ParseConfig(raw); err != nil {
		return false, err
	}
	dir, err := s.openConfigDirForWrite()
	if err != nil {
		return false, err
	}
	defer dir.Close()
	var st unix.Stat_t
	switch err := unix.Fstatat(int(dir.Fd()), policyFileName, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return true, nil
	case !errors.Is(err, syscall.ENOENT):
		return false, &fs.PathError{Op: "fstatat", Path: filepath.Join(dir.Name(), policyFileName), Err: err}
	}
	return false, s.writeAtomic(dir, policyFileName, raw, s.ownerUID, s.ownerGID, 0o600, nil)
}
