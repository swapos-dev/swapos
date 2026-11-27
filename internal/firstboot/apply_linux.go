package firstboot

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	doasFile       = "swapos-admin.conf"
	adminShell     = "/bin/sh"
	maxKeysFile    = 256 << 10
	authorizedKeys = "authorized_keys"
)

var errNoDataVolume = errors.New("the data volume is not mounted")

// savedAdmin loads the configured admin from the mounted data volume, if that
// volume is the only one it can be (checkDataDevice).
func (s *system) savedAdmin(ctx context.Context) (adminConfig, error) {
	m, mounted, err := s.dataVolume()
	if err != nil {
		return adminConfig{}, err
	}
	if !mounted {
		return adminConfig{}, errNoDataVolume
	}
	if err := s.checkDataDevice(ctx, m); err != nil {
		return adminConfig{}, fmt.Errorf("no admin is set up: %w", err)
	}
	return s.loadAdminConfig()
}

// applied is what apply set up.
type applied struct {
	name string
	keys []PublicKey // the saved keys
	// restricted are those of them that authorized_keys already holds only with
	// options; no unrestricted line was added for them.
	restricted []PublicKey
}

// apply recreates the configured admin on this boot's /etc and /home (ADR-0016,
// ADR-0017). It is safe to run again. The doas rule of an earlier run is removed
// before anything else and written again last: whatever fails, and whoever the
// admin is now, no account keeps root access that this run did not give it.
func (s *system) apply(ctx context.Context) (res applied, err error) {
	if err := s.removeDoasRule(); err != nil {
		return applied{}, fmt.Errorf("cannot remove the old doas rule: %w", err)
	}
	defer func() {
		if err == nil {
			return
		}
		res = applied{}
		// The rule may be in place although writing it failed (directory sync).
		if rerr := s.removeDoasRule(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("cannot remove the doas rule: %w", rerr))
		}
	}()
	c, err := s.savedAdmin(ctx)
	if err != nil {
		return res, err
	}
	keys, err := c.keys() // loading validated it; this also yields the keys
	if err != nil {
		return res, err
	}
	acct, err := s.checkAdminAccount(c.Username)
	if err != nil {
		return res, err
	}
	created := acct == nil
	if created {
		if acct, err = s.createAdmin(ctx, c.Username); err != nil {
			return res, err
		}
	}
	if err := s.allowKeyLogin(ctx, acct.name, created); err != nil {
		return res, err
	}
	restricted, err := s.installKeys(acct, keys)
	if err != nil {
		return res, err
	}
	if err := s.installDoasRule(ctx, acct.name); err != nil {
		return res, err
	}
	return applied{name: acct.name, keys: keys, restricted: restricted}, nil
}

// removeDoasRule removes the rule of swapos init. A missing one is fine.
func (s *system) removeDoasRule() error {
	dir, err := openDirNoFollow(s.doasDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	err = syscall.Unlinkat(int(dir.Fd()), doasFile)
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return &fs.PathError{Op: "unlinkat", Path: filepath.Join(s.doasDir, doasFile), Err: err}
	}
	return dir.Sync()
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
// public keys too. "*" matches no password and locks nothing. On an existing
// account an empty field and a locked one, even a locked hash, become "*". An
// unlocked password hash that user-data set is left alone; with the doas rule that
// password then gives root.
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
// trusted: see fs_linux.go. It returns the keys that mergeKeys held back.
func (s *system) installKeys(a *account, keys []PublicKey) ([]PublicKey, error) {
	base, err := openDirNoFollow(s.homeBase)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	home, err := openDirAt(base, filepath.Base(a.home))
	if err != nil {
		return nil, fmt.Errorf("home directory (a symlink is refused): %w", err)
	}
	defer home.Close()
	fi, err := home.Stat()
	if err != nil {
		return nil, err
	}
	if uid, ok := s.fileOwner(fi); !ok || uid != a.uid {
		return nil, fmt.Errorf("%s does not belong to %q", home.Name(), a.name)
	}
	// busybox adduser leaves 2755.
	if err := home.Chmod(0o700); err != nil {
		return nil, err
	}

	if _, err := mkdirAt(home, ".ssh", 0o700); err != nil {
		return nil, err
	}
	ssh, err := openDirAt(home, ".ssh")
	if err != nil {
		return nil, fmt.Errorf(".ssh (a symlink is refused): %w", err)
	}
	defer ssh.Close()
	if fi, err = ssh.Stat(); err != nil {
		return nil, err
	}
	if uid, ok := s.fileOwner(fi); !ok || (uid != a.uid && uid != s.ownerUID) {
		return nil, fmt.Errorf("%s does not belong to %q", ssh.Name(), a.name)
	}
	if err := s.chown(ssh, a.uid, a.gid); err != nil {
		return nil, err
	}
	if err := ssh.Chmod(0o700); err != nil {
		return nil, err
	}

	old, err := readRegular(ssh, authorizedKeys, maxKeysFile, nil)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	merged, restricted := mergeKeys(old, keys)
	return restricted, s.writeAtomic(ssh, authorizedKeys, merged, a.uid, a.gid, 0o600, nil)
}

// mergeKeys appends the keys that are not in the file yet. A key that is there
// with options (restrict, command=, from=, cert-authority, ...) gets no second,
// unrestricted line; those are also returned. Keys are compared by their data,
// whatever the comment. A line without options counts if its type matches too.
func mergeKeys(old []byte, keys []PublicKey) (merged []byte, restricted []PublicKey) {
	plain, optioned := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(string(old), "\n") {
		typ, blob, options, ok := splitKeyLine(line)
		switch {
		case !ok:
		case options:
			optioned[keyData(blob)] = true
		default:
			plain[typ+" "+keyData(blob)] = true
		}
	}
	out := append([]byte(nil), old...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	for _, k := range keys {
		data := keyData(k.Blob)
		switch id := k.Type + " " + data; {
		case plain[id]:
		case optioned[data]:
			restricted = append(restricted, k)
		default:
			plain[id] = true
			out = append(out, k.Line()+"\n"...)
		}
	}
	return out, restricted
}

// keyData is the decoded key, so that two spellings of the same base64 match.
func keyData(blob string) string {
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return "invalid " + blob
	}
	return string(raw)
}

// splitKeyLine splits an authorized_keys line as sshd does: options, if any, are
// the first field, in which double quotes protect spaces and \" is a quote. ok is
// false for comments, empty and incomplete lines.
func splitKeyLine(line string) (typ, blob string, options, ok bool) {
	line = strings.TrimLeft(line, " \t")
	if line == "" || line[0] == '#' {
		return "", "", false, false
	}
	f := strings.Fields(line)
	if _, known := keyShapes[f[0]]; !known {
		quoted := false
		i := 0
		for ; i < len(line) && (quoted || (line[i] != ' ' && line[i] != '\t')); i++ {
			switch {
			case line[i] == '\\' && i+1 < len(line) && line[i+1] == '"':
				i++
			case line[i] == '"':
				quoted = !quoted
			}
		}
		f = strings.Fields(line[i:])
		options = true
	}
	if len(f) < 2 {
		return "", "", false, false
	}
	return f[0], f[1], options, true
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
