package firstboot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	configDirName  = "config"
	adminFileName  = "admin.json"
	configVersion  = 1
	maxConfigBytes = 512 << 10 // maxKeys lines of maxKeyLine bytes, with room to spare
)

// adminConfig is <data volume>/config/admin.json (ADR-0017).
type adminConfig struct {
	Version  int      `json:"version"`
	Username string   `json:"username"`
	SSHKeys  []string `json:"ssh_keys"`
}

var adminFields = map[string]bool{"version": true, "username": true, "ssh_keys": true}

// errNotConfigured means that there is no admin.json yet.
var errNotConfigured = errors.New("no admin is configured")

// keys validates the whole config and returns its parsed keys.
func (c adminConfig) keys() ([]PublicKey, error) {
	if c.Version != configVersion {
		return nil, fmt.Errorf("unsupported version %d (want %d)", c.Version, configVersion)
	}
	if err := ValidateUsername(c.Username); err != nil {
		return nil, fmt.Errorf("username: %w", err)
	}
	if len(c.SSHKeys) == 0 || len(c.SSHKeys) > maxKeys {
		return nil, fmt.Errorf("ssh_keys: want 1 to %d keys, got %d", maxKeys, len(c.SSHKeys))
	}
	out := make([]PublicKey, 0, len(c.SSHKeys))
	for i, line := range c.SSHKeys {
		k, err := ParsePublicKey(line)
		if err != nil {
			return nil, fmt.Errorf("ssh_keys[%d]: %w", i, err)
		}
		if k.Line() != line {
			return nil, fmt.Errorf("ssh_keys[%d]: extra spaces", i)
		}
		out = append(out, k)
	}
	return out, nil
}

// decodeAdminConfig parses and validates admin.json: one object, only the known
// fields, spelled exactly, each at most once, and nothing after it.
func decodeAdminConfig(data []byte) (adminConfig, error) {
	var c adminConfig
	// encoding/json matches field names without regard to case and lets a
	// repeated field win silently, so look at the names themselves first.
	if err := checkFieldNames(data); err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return c, errors.New("data after the JSON object")
	}
	_, err := c.keys()
	return c, err
}

func checkFieldNames(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return errors.New("not a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		name, ok := tok.(string)
		if !ok || !adminFields[name] {
			return fmt.Errorf("unknown field %q", name)
		}
		if seen[name] {
			return fmt.Errorf("field %q appears twice", name)
		}
		seen[name] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

func (s *system) adminPath() string {
	return filepath.Join(s.dataDir, configDirName, adminFileName)
}

// openRootOnlyDir opens a directory and checks owner and mode on the handle.
func (s *system) openRootOnlyDir(path string) (*os.File, error) {
	d, err := openDirNoFollow(path)
	if err != nil {
		return nil, err
	}
	fi, err := d.Stat()
	if err == nil {
		err = s.checkRootOnly(path, fi)
	}
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// readConfigFile reads one file of <data volume>/config with the strict checks:
// root-only directories, no symlink, a regular file with a single link, owned by
// root and closed to group and others, at most limit bytes. A missing config
// directory or file is errNotConfigured. The caller must have checked that the
// data volume is mounted.
func (s *system) readConfigFile(name string, limit int64) ([]byte, error) {
	data, err := s.openRootOnlyDir(s.dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	dir, err := openDirAt(data, configDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("%w (it must be a directory, not a symlink)", err)
	}
	defer dir.Close()
	fi, err := dir.Stat()
	if err != nil {
		return nil, err
	}
	if err := s.checkRootOnly(dir.Name(), fi); err != nil {
		return nil, err
	}
	raw, err := readRegular(dir, name, limit, s.checkRootOnly)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotConfigured
	}
	return raw, err
}

// openConfigDirForWrite opens <data volume>/config, creating it 0700; the
// caller closes it.
func (s *system) openConfigDirForWrite() (*os.File, error) {
	data, err := s.openRootOnlyDir(s.dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if _, err := mkdirAt(data, configDirName, 0o700); err != nil {
		return nil, err
	}
	dir, err := openDirAt(data, configDirName)
	if err != nil {
		return nil, fmt.Errorf("%w (it must be a directory, not a symlink)", err)
	}
	fi, err := dir.Stat()
	if err == nil {
		if uid, ok := s.fileOwner(fi); !ok || uid != s.ownerUID {
			err = fmt.Errorf("%s is not owned by uid %d", dir.Name(), s.ownerUID)
		}
	}
	if err == nil {
		err = dir.Chmod(0o700)
	}
	if err == nil {
		err = data.Sync()
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// loadAdminConfig reads the saved admin. It fails closed: any doubt about who
// could have written the file, or about its content, is an error. The caller must
// have checked that the data volume is mounted.
func (s *system) loadAdminConfig() (adminConfig, error) {
	var none adminConfig
	raw, err := s.readConfigFile(adminFileName, maxConfigBytes)
	if err != nil {
		return none, err
	}
	c, err := decodeAdminConfig(raw)
	if err != nil {
		return none, fmt.Errorf("%s: %w", s.adminPath(), err)
	}
	return c, nil
}

// saveAdminConfig writes admin.json (0600 in a 0700 directory) atomically.
func (s *system) saveAdminConfig(c adminConfig) error {
	if _, err := c.keys(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir, err := s.openConfigDirForWrite()
	if err != nil {
		return err
	}
	defer dir.Close()
	return s.writeAtomic(dir, adminFileName, append(raw, '\n'), s.ownerUID, s.ownerGID, 0o600, nil)
}
