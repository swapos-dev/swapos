package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// maxCredentialsSize caps what TokenFromConfigDir reads.
const maxCredentialsSize = 64 << 10

// Errors of the credentials file. They never include file content.
var (
	ErrCredentialsTooLarge = errors.New("usage: credentials file too large")
	ErrBadCredentials      = errors.New("usage: credentials file unreadable")
)

type credentials struct {
	ClaudeAiOauth *struct {
		AccessToken  string   `json:"accessToken"`
		RefreshToken string   `json:"refreshToken"`
		ExpiresAt    *float64 `json:"expiresAt"` // epoch milliseconds
		Scopes       []string `json:"scopes"`
	} `json:"claudeAiOauth"`
}

// TokenFromConfigDir returns the OAuth access token stored in
// <dir>/.credentials.json. The file is opened with O_NOFOLLOW and read up to
// 64 KiB. An expired token gives ErrTokenExpired and a setup token (no refresh
// token, scopes exactly [user:inference]) gives ErrNoUsageScope, both without
// any request being made. The token is never refreshed here (ADR-0012).
func TokenFromConfigDir(dir string) (string, error) {
	return tokenFromConfigDir(dir, time.Now())
}

func tokenFromConfigDir(dir string, now time.Time) (string, error) {
	path := filepath.Join(dir, ".credentials.json")
	// Refuse anything but a regular file before opening: opening a FIFO a job
	// planted here would block the daemon. O_NONBLOCK covers the race between
	// this check and the open; the fd is checked again below.
	li, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrNoToken
		}
		return "", ErrBadCredentials
	}
	if !li.Mode().IsRegular() {
		return "", ErrBadCredentials
	}
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow|noBlock, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrNoToken
		}
		// Do not wrap err: *PathError carries the path, harmless, but keep a stable class.
		return "", ErrBadCredentials
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", ErrBadCredentials
	}
	if fi.Size() > maxCredentialsSize {
		return "", ErrCredentialsTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialsSize+1))
	if err != nil {
		return "", ErrBadCredentials
	}
	if len(data) > maxCredentialsSize {
		return "", ErrCredentialsTooLarge
	}
	return tokenFromData(data, now)
}

// TokenFromCredentials is TokenFromConfigDir on the bytes of a credentials file
// that the caller read safely (creds.Materializer.ReadConfigFile): the same
// checks of size, shape, scope and expiry, with no file access.
func TokenFromCredentials(data []byte) (string, error) {
	if len(data) > maxCredentialsSize {
		return "", ErrCredentialsTooLarge
	}
	return tokenFromData(data, time.Now())
}

func tokenFromData(data []byte, now time.Time) (string, error) {
	var c credentials
	if json.Unmarshal(data, &c) != nil {
		return "", ErrBadCredentials
	}
	o := c.ClaudeAiOauth
	if o == nil || o.AccessToken == "" {
		return "", ErrNoToken
	}
	if o.RefreshToken == "" && len(o.Scopes) == 1 && o.Scopes[0] == "user:inference" {
		return "", ErrNoUsageScope
	}
	if o.ExpiresAt != nil && !now.Before(time.UnixMilli(int64(*o.ExpiresAt))) {
		return "", ErrTokenExpired
	}
	return o.AccessToken, nil
}

// ConfigDirToken adapts TokenFromConfigDir to EndpointSource.Token: dirOf maps
// an account name to its materialised config dir.
func ConfigDirToken(dirOf func(account string) (string, bool)) func(string) (string, error) {
	return func(acct string) (string, error) {
		dir, ok := dirOf(acct)
		if !ok {
			return "", fmt.Errorf("%w: unknown account", ErrNoToken)
		}
		return TokenFromConfigDir(dir)
	}
}
