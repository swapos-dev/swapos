package firstboot

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxKeyLine bounds one public key line. A 16384-bit RSA key needs about
	// 2800 characters.
	maxKeyLine = 8192
	// maxKeys bounds the number of keys of the admin.
	maxKeys = 32
)

var usernameRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,30}$`)

// reservedUsers can never be the admin, whether or not the account exists.
var reservedUsers = map[string]bool{"root": true, jobUserName: true}

const jobUserName = "swapos-job" // ADR-0014

// ValidateUsername checks the name of the admin account. It does not look at the
// accounts of the system; see CheckAdminAccount.
func ValidateUsername(name string) error {
	if !usernameRE.MatchString(name) {
		return errors.New("invalid user name: use 1 to 31 characters, a-z, 0-9, _ and -, starting with a letter or _")
	}
	if reservedUsers[name] {
		return fmt.Errorf("%q is reserved and cannot be the admin", name)
	}
	return nil
}

// PublicKey is a validated SSH public key.
type PublicKey struct {
	Type    string
	Blob    string // base64, as in authorized_keys
	Comment string
}

// Line is the key as an authorized_keys line, without options.
func (k PublicKey) Line() string {
	if k.Comment == "" {
		return k.Type + " " + k.Blob
	}
	return k.Type + " " + k.Blob + " " + k.Comment
}

// Fingerprint is the SHA256 fingerprint as ssh-keygen prints it.
func (k PublicKey) Fingerprint() string {
	raw, err := base64.StdEncoding.DecodeString(k.Blob)
	if err != nil {
		return "invalid"
	}
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// ErrPrivateKey means that the input looks like a private key.
var ErrPrivateKey = errors.New("this looks like a PRIVATE key: never paste it anywhere; " +
	"paste the public key (usually the file ending in .pub). If it left your machine, replace the key pair")

// looksPrivate recognises the usual private key file formats.
func looksPrivate(line string) bool {
	return strings.Contains(line, "PRIVATE KEY") ||
		strings.HasPrefix(line, "-----BEGIN") ||
		strings.HasPrefix(line, "PuTTY-User-Key-File")
}

// keyShapes lists the accepted key types and the fields that follow the type
// string in the key blob: -1 is a field of any non-zero length, a positive number
// is an exact length.
var keyShapes = map[string][]int{
	"ssh-ed25519":                        {32},
	"ssh-rsa":                            {-1, -1},     // e, n
	"ecdsa-sha2-nistp256":                {-1, 65},     // curve, point
	"ecdsa-sha2-nistp384":                {-1, 97},     // curve, point
	"ecdsa-sha2-nistp521":                {-1, 133},    // curve, point
	"sk-ssh-ed25519@openssh.com":         {32, -1},     // key, application
	"sk-ecdsa-sha2-nistp256@openssh.com": {-1, 65, -1}, // curve, point, application
}

var keyCurves = map[string]string{
	"ecdsa-sha2-nistp256":                "nistp256",
	"ecdsa-sha2-nistp384":                "nistp384",
	"ecdsa-sha2-nistp521":                "nistp521",
	"sk-ecdsa-sha2-nistp256@openssh.com": "nistp256",
}

// ParsePublicKey validates one authorized_keys line without options:
// "<type> <base64> [comment]". The error messages never repeat the input.
func ParsePublicKey(line string) (PublicKey, error) {
	var none PublicKey
	if looksPrivate(line) {
		return none, ErrPrivateKey
	}
	if len(line) > maxKeyLine {
		return none, errors.New("the line is too long for a public key")
	}
	if !utf8.ValidString(line) {
		return none, errors.New("the line is not valid UTF-8")
	}
	for _, r := range line {
		// Cf covers invisible format characters such as bidi overrides.
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return none, errors.New("the line contains control characters")
		}
	}
	typ, rest, _ := strings.Cut(line, " ")
	shape, ok := keyShapes[typ]
	if !ok {
		return none, errors.New("the line does not start with a supported key type " +
			"(ssh-ed25519, ssh-rsa, ecdsa-sha2-nistp256/384/521 or an sk- key); " +
			"authorized_keys options are not allowed")
	}
	blob, comment, _ := strings.Cut(strings.TrimLeft(rest, " "), " ")
	raw, err := base64.StdEncoding.Strict().DecodeString(blob)
	if err != nil || len(raw) == 0 {
		return none, errors.New("the key data is not valid base64 (is the line complete?)")
	}
	field, raw, ok := sshString(raw)
	if !ok || string(field) != typ {
		return none, errors.New("the key data does not match the key type")
	}
	for i, want := range shape {
		field, raw, ok = sshString(raw)
		if !ok || len(field) == 0 || (want > 0 && len(field) != want) {
			return none, errors.New("the key data is truncated or malformed")
		}
		if curve := keyCurves[typ]; i == 0 && curve != "" && string(field) != curve {
			return none, errors.New("the key data does not match the key type")
		}
	}
	if len(raw) != 0 {
		return none, errors.New("the key data has trailing bytes")
	}
	return PublicKey{Type: typ, Blob: blob, Comment: strings.Trim(comment, " ")}, nil
}

// sshString splits one length-prefixed string (RFC 4251) off b.
func sshString(b []byte) (field, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}
