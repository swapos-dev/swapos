package firstboot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

const (
	doasFile       = "swapos-admin.conf"
	adminShell     = "/bin/sh"
	maxKeysFile    = 256 << 10
	authorizedKeys = "authorized_keys"
)

var errNoDataVolume = errors.New("the data volume is not mounted")

// savedAdmin loads the configured admin from the mounted data volume.
func (s *system) savedAdmin() (adminConfig, error) {
	_, mounted, err := s.dataVolume()
	if err != nil {
		return adminConfig{}, err
	}
	if !mounted {
		return adminConfig{}, errNoDataVolume
	}
	return s.loadAdminConfig()
}

// apply recreates the configured admin on this boot's /etc and /home (ADR-0016,
// ADR-0017). It is safe to run again. Everything is checked before the first
// change, and the doas rule comes last: an account that could not be set up
// completely gets no root access. It returns the admin's name.
func (s *system) apply(ctx context.Context) (string, error) {
	c, err := s.savedAdmin()
	if err != nil {
		return "", err
	}
	keys, err := c.keys() // loading validated it; this also yields the keys
	if err != nil {
		return "", err
	}
	acct, err := s.checkAdminAccount(c.Username)
	if err != nil {
		return "", err
	}
	created := acct == nil
	if created {
		if acct, err = s.createAdmin(ctx, c.Username); err != nil {
			return "", err
		}
	}
	if err := s.allowKeyLogin(ctx, acct.name, created); err != nil {
		return "", err
	}
	if err := s.installKeys(acct, keys); err != nil {
		return "", err
	}
	if err := s.installDoasRule(ctx, acct.name); err != nil {
		return "", err
	}
	return acct.name, nil
}

// createAdmin makes the user with busybox adduser. name has passed
// checkAdminAccount; it is one element of an argument vector.
func (s *system) createAdmin(ctx context.Context, name string) (*account, error) {
	home := filepath.Join(s.homeBase, name)
	if err := s.mustRun(ctx, nil, toolAdduser, "-D", "-h", home, "-s", adminShell, name); err != nil {
		return nil, err
	}
	a, err := s.checkAdminAccount(name)
	if err == nil && a == nil {
		err = fmt.Errorf("adduser did not create %q", name)
	}
	return a, err
}

// allowKeyLogin makes sure that no password works for the account while SSH keys
// do. "adduser -D" leaves "!" in the shadow file. sshd without PAM (Alpine's)
// treats a password field that starts with "!" as a locked account and refuses
// public keys too. "*" matches no password and locks nothing. A real password
// hash that user-data set on an existing account is left alone.
func (s *system) allowKeyLogin(ctx context.Context, name string, created bool) error {
	field, err := s.passwordField(name)
	if err != nil {
		return err
	}
	if !created && field != "" && !strings.HasPrefix(field, "!") {
		return nil
	}
	if field != "*" {
		if err := s.mustRun(ctx, []byte(name+":*\n"), toolChpass, "-e"); err != nil {
			return err
		}
	}
	if field, err = s.passwordField(name); err != nil {
		return err
	}
	if field != "*" {
		return fmt.Errorf("the password field of %q was not set", name)
	}
	return nil
}

// installKeys adds the keys to ~/.ssh/authorized_keys and keeps the lines that
// are there. The home directory belongs to the user, so nothing in it is
// trusted: see fs_linux.go.
func (s *system) installKeys(a *account, keys []PublicKey) error {
	base, err := openDirNoFollow(s.homeBase)
	if err != nil {
		return err
	}
	defer base.Close()
	home, err := openDirAt(base, filepath.Base(a.home))
	if err != nil {
		return fmt.Errorf("home directory (a symlink is refused): %w", err)
	}
	defer home.Close()
	fi, err := home.Stat()
	if err != nil {
		return err
	}
	if uid, ok := s.fileOwner(fi); !ok || uid != a.uid {
		return fmt.Errorf("%s does not belong to %q", home.Name(), a.name)
	}
	// busybox adduser leaves 2755.
	if err := home.Chmod(0o700); err != nil {
		return err
	}

	if _, err := mkdirAt(home, ".ssh", 0o700); err != nil {
		return err
	}
	ssh, err := openDirAt(home, ".ssh")
	if err != nil {
		return fmt.Errorf(".ssh (a symlink is refused): %w", err)
	}
	defer ssh.Close()
	if fi, err = ssh.Stat(); err != nil {
		return err
	}
	if uid, ok := s.fileOwner(fi); !ok || (uid != a.uid && uid != s.ownerUID) {
		return fmt.Errorf("%s does not belong to %q", ssh.Name(), a.name)
	}
	if err := s.chown(ssh, a.uid, a.gid); err != nil {
		return err
	}
	if err := ssh.Chmod(0o700); err != nil {
		return err
	}

	old, err := readRegular(ssh, authorizedKeys, maxKeysFile, nil)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.writeAtomic(ssh, authorizedKeys, mergeKeys(old, keys), a.uid, a.gid, 0o600, nil)
}

// mergeKeys appends the keys that are not in the file yet. A key counts as there
// if a line starts with its type and data: such a line has no options, whatever
// its comment.
func mergeKeys(old []byte, keys []PublicKey) []byte {
	present := map[string]bool{}
	for _, line := range strings.Split(string(old), "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			present[f[0]+" "+f[1]] = true
		}
	}
	out := append([]byte(nil), old...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	for _, k := range keys {
		if id := k.Type + " " + k.Blob; !present[id] {
			present[id] = true
			out = append(out, k.Line()+"\n"...)
		}
	}
	return out
}

// doasRule lets the admin, and nobody else, become root without a password (the
// account has none). The name is quoted: doas then never reads it as one of its
// keywords. ValidateUsername allows no character that could end the quotes.
func doasRule(name string) []byte {
	return []byte("# written by swapos init apply (ADR-0017)\npermit nopass \"" + name + "\"\n")
}

// installDoasRule writes /etc/doas.d/swapos-admin.conf. doas gives up on all its
// rules when one file does not parse, so the new file is checked before it gets
// a name that doas reads.
func (s *system) installDoasRule(ctx context.Context, name string) error {
	if err := ValidateUsername(name); err != nil {
		return err
	}
	dir, err := s.openRootOnlyDir(s.doasDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return s.writeAtomic(dir, doasFile, doasRule(name), s.ownerUID, s.ownerGID, 0o640, func(tmp string) error {
		return s.mustRun(ctx, nil, toolDoas, "-C", tmp)
	})
}
