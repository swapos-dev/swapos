package firstboot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// Accounts below firstUserID are system accounts, and the ids from
	// lastUserID up are reserved ("nobody" is 65534).
	firstUserID = 1000
	lastUserID  = 60000
	jobUserID   = 900 // ADR-0014
)

type account struct {
	name     string
	uid, gid int
	home     string
	shell    string
}

// records reads a colon separated account file.
func records(path string, fields int) ([][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) != fields {
			return nil, fmt.Errorf("%s: a line has %d fields, want %d", path, len(f), fields)
		}
		out = append(out, f)
	}
	return out, nil
}

// lookupUser returns nil if there is no such user.
func (s *system) lookupUser(name string) (*account, error) {
	users, err := records(s.passwd, 7)
	if err != nil {
		return nil, err
	}
	for _, f := range users {
		if f[0] != name {
			continue
		}
		uid, err1 := strconv.Atoi(f[2])
		gid, err2 := strconv.Atoi(f[3])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("%s: bad ids for %s", s.passwd, name)
		}
		return &account{name: name, uid: uid, gid: gid, home: f[5], shell: f[6]}, nil
	}
	return nil, nil
}

func (s *system) groupExists(name string) (bool, error) {
	groups, err := records(s.group, 4)
	if err != nil {
		return false, err
	}
	for _, f := range groups {
		if f[0] == name {
			return true, nil
		}
	}
	return false, nil
}

// passwordField returns the user's password field in the shadow file.
func (s *system) passwordField(name string) (string, error) {
	users, err := records(s.shadow, 9)
	if err != nil {
		return "", err
	}
	for _, f := range users {
		if f[0] == name {
			return f[1], nil
		}
	}
	return "", fmt.Errorf("%s: no entry for %s", s.shadow, name)
}

// checkAdminAccount decides whether name can be the admin on this system. It
// returns the account if it already exists (tiny-cloud may have made it), nil if
// it has to be created.
func (s *system) checkAdminAccount(name string) (*account, error) {
	if err := ValidateUsername(name); err != nil {
		return nil, err
	}
	a, err := s.lookupUser(name)
	if err != nil {
		return nil, err
	}
	home := filepath.Join(s.homeBase, name)
	if a == nil {
		taken, err := s.groupExists(name)
		if err != nil {
			return nil, err
		}
		if taken {
			return nil, fmt.Errorf("a group named %q already exists", name)
		}
		// adduser would hand an existing directory to the new user.
		if _, err := os.Lstat(home); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s already exists but there is no user %q (%v)", home, name, err)
		}
		return nil, nil
	}
	if a.uid < firstUserID || a.uid >= lastUserID {
		return nil, fmt.Errorf("%q is a system account (uid %d)", name, a.uid)
	}
	if a.gid == 0 || a.gid == jobUserID {
		return nil, fmt.Errorf("%q has the primary group %d, which an admin cannot have", name, a.gid)
	}
	if filepath.Dir(a.home) != s.homeBase || filepath.Clean(a.home) != a.home {
		return nil, fmt.Errorf("the home directory of %q is not directly in %s", name, s.homeBase)
	}
	// sshd accepts such a login (the shell exists and is executable) but runs
	// every command through the shell: the admin could do nothing, not even doas.
	if base := filepath.Base(a.shell); base == "nologin" || base == "false" {
		return nil, fmt.Errorf("%q has the shell %q, which refuses logins: choose another name, or give the account a login shell",
			name, a.shell)
	}
	return a, nil
}
