package firstboot

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// maxLoginServer bounds the login server URL.
	maxLoginServer = 256
	// A pre-auth key is about 60 characters (Tailscale) or 48 (headscale).
	minAuthKey = 8
	maxAuthKey = 256
)

var authKeyRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ValidateLoginServer checks the optional login server URL of the tailnet step.
// Only a plain https URL is accepted: scheme and host, an optional port and an
// optional path; no user name, password, query or fragment. The result is the URL
// as it is passed on.
func ValidateLoginServer(raw string) (string, error) {
	if raw == "" || len(raw) > maxLoginServer {
		return "", fmt.Errorf("the login server URL must be 1 to %d characters", maxLoginServer)
	}
	for _, r := range raw {
		if r <= ' ' || r >= 0x7f {
			return "", errors.New("the login server URL has a space, control or non-ASCII character")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("the login server URL cannot be parsed")
	}
	switch {
	case u.Scheme != "https":
		return "", errors.New("the login server URL must start with https://")
	case u.Opaque != "" || u.Hostname() == "":
		return "", errors.New("the login server URL has no host name")
	case u.User != nil:
		return "", errors.New("the login server URL must not contain a user name or password")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#"):
		return "", errors.New("the login server URL must not contain a query or fragment")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return "", errors.New("the login server URL has an invalid port")
		}
	}
	return u.String(), nil
}

// ValidateAuthKey checks the shape of a pre-auth key. Its error never contains
// the key. The characters allowed keep the key inert as file content.
func ValidateAuthKey(key string) error {
	if len(key) < minAuthKey || len(key) > maxAuthKey || !authKeyRE.MatchString(key) {
		return fmt.Errorf("the pre-auth key does not look like one (%d to %d characters of A-Z a-z 0-9 _ . -)",
			minAuthKey, maxAuthKey)
	}
	return nil
}
