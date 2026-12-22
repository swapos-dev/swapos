package firstboot

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// wire encodes length-prefixed SSH strings.
func wire(fields ...[]byte) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func keyLine(typ string, fields ...[]byte) string {
	all := append([][]byte{[]byte(typ)}, fields...)
	return typ + " " + base64.StdEncoding.EncodeToString(wire(all...))
}

// newKey makes a fresh ed25519 public key line.
func newKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return keyLine("ssh-ed25519", pub)
}

func ecPoint(t *testing.T, c elliptic.Curve) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(c, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestValidateUsername(t *testing.T) {
	for _, ok := range []string{"a", "_x", "admin", "alpine", "a-b_c9", strings.Repeat("a", 31), "permit", "as"} {
		if err := ValidateUsername(ok); err != nil {
			t.Errorf("ValidateUsername(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "root", "swapos-job", "Admin", "9a", "-a", "a b", "a.b", "a$",
		"a\n", "a;id", "../a", "a/b", `a"`, ":wheel", "ä", strings.Repeat("a", 32)} {
		if err := ValidateUsername(bad); err == nil {
			t.Errorf("ValidateUsername(%q) = nil, want an error", bad)
		}
	}
}

func TestParsePublicKeyAccepts(t *testing.T) {
	ed := make([]byte, 32)
	lines := []string{
		newKey(t),
		newKey(t) + " me@laptop",
		newKey(t) + " a comment with spaces",
		keyLine("ssh-rsa", []byte{1, 0, 1}, append([]byte{0}, make([]byte, 256)...)),
		keyLine("ecdsa-sha2-nistp256", []byte("nistp256"), ecPoint(t, elliptic.P256())),
		keyLine("ecdsa-sha2-nistp384", []byte("nistp384"), ecPoint(t, elliptic.P384())),
		keyLine("ecdsa-sha2-nistp521", []byte("nistp521"), ecPoint(t, elliptic.P521())),
		keyLine("sk-ssh-ed25519@openssh.com", ed, []byte("ssh:")),
		keyLine("sk-ecdsa-sha2-nistp256@openssh.com", []byte("nistp256"), ecPoint(t, elliptic.P256()), []byte("ssh:")),
	}
	for _, l := range lines {
		k, err := ParsePublicKey(l)
		if err != nil {
			t.Errorf("ParsePublicKey(%.40q) = %v", l, err)
			continue
		}
		if k.Line() != l {
			t.Errorf("Line() = %q, want %q", k.Line(), l)
		}
		if !strings.HasPrefix(k.Fingerprint(), "SHA256:") {
			t.Errorf("Fingerprint() = %q", k.Fingerprint())
		}
	}
}

func TestParsePublicKeyRefuses(t *testing.T) {
	good := newKey(t)
	blob := strings.TrimPrefix(good, "ssh-ed25519 ")
	cases := map[string]string{
		"empty":              "",
		"options":            `command="/bin/sh" ` + good,
		"restrict option":    "restrict " + good,
		"unknown type":       keyLine("ssh-dss", []byte("x")),
		"certificate":        keyLine("ssh-ed25519-cert-v01@openssh.com", []byte("x")),
		"leading space":      " " + good,
		"type only":          "ssh-ed25519",
		"not base64":         "ssh-ed25519 !!!!",
		"cut off":            good[:len(good)-8],
		"type mismatch":      "ssh-rsa " + blob,
		"short ed25519":      keyLine("ssh-ed25519", make([]byte, 31)),
		"missing field":      keyLine("ssh-rsa", []byte{1, 0, 1}),
		"trailing bytes":     keyLine("ssh-ed25519", make([]byte, 32), []byte("x")),
		"huge length":        "ssh-ed25519 " + base64.StdEncoding.EncodeToString([]byte{0xff, 0xff, 0xff, 0xff, 1}),
		"wrong curve":        keyLine("ecdsa-sha2-nistp256", []byte("nistp384"), make([]byte, 65)),
		"newline":            good + "\n" + good,
		"carriage return":    good + " c\r",
		"tab":                strings.Replace(good, " ", "\t", 1),
		"nul in comment":     good + " a\x00b",
		"escape in comment":  good + " \x1b[2J",
		"bidi in comment":    good + " ‮x",
		"line separator":     good + " a b",
		"invalid utf8":       good + " \xff",
		"too long":           good + " " + strings.Repeat("a", maxKeyLine),
		"two keys, one line": "ssh-ed25519" + " " + blob + blob,
	}
	for name, l := range cases {
		if _, err := ParsePublicKey(l); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParsePublicKeyRefusesPrivateKeys(t *testing.T) {
	// Built at run time so that secret scanners do not take this file for a key.
	marker := "PRIVATE" + " KEY"
	for _, l := range []string{
		"-----BEGIN OPENSSH " + marker + "-----",
		"-----BEGIN RSA " + marker + "-----",
		"---- BEGIN SSH2 ENCRYPTED " + marker + " ----",
		"PuTTY-User-Key-File-3: ssh-ed25519",
	} {
		_, err := ParsePublicKey(l)
		if !errors.Is(err, ErrPrivateKey) {
			t.Errorf("ParsePublicKey(%q) = %v, want ErrPrivateKey", l, err)
		}
	}
}

func TestParsePublicKeyErrorsDoNotEchoInput(t *testing.T) {
	secret := "hunter2secret"
	for _, l := range []string{secret, "ssh-ed25519 " + secret, "-----BEGIN " + secret} {
		_, err := ParsePublicKey(l)
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("error for %q = %v", l, err)
		}
	}
}
