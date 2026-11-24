package usage

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeCreds(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func creds(extra string) string {
	return `{"claudeAiOauth":{"accessToken":"` + testToken + `"` + extra + `}}`
}

func TestTokenFromConfigDir(t *testing.T) {
	now := t0
	future := t0.Add(time.Hour).UnixMilli()
	past := t0.Add(-time.Minute).UnixMilli()
	ms := func(n int64) string { return `,"expiresAt":` + strconv.FormatInt(n, 10) }
	cases := []struct {
		name string
		json string
		want error
	}{
		{"ok", creds(ms(future) + `,"refreshToken":"r","scopes":["user:inference","user:profile"]`), nil},
		{"ok no expiry", creds(``), nil},
		{"expired", creds(ms(past) + `,"refreshToken":"r"`), ErrTokenExpired},
		{"expired exactly now", creds(ms(now.UnixMilli())), ErrTokenExpired},
		{"setup token", creds(ms(future) + `,"scopes":["user:inference"]`), ErrNoUsageScope},
		{"setup token expired", creds(ms(past) + `,"scopes":["user:inference"]`), ErrNoUsageScope},
		{"inference only but refreshable", creds(ms(future) + `,"refreshToken":"r","scopes":["user:inference"]`), nil},
		{"no oauth", `{}`, ErrNoToken},
		{"empty token", `{"claudeAiOauth":{"accessToken":""}}`, ErrNoToken},
		{"bad json", `{"claudeAiOauth":`, ErrBadCredentials},
		{"wrong type", `{"claudeAiOauth":{"accessToken":5}}`, ErrBadCredentials},
	}
	for _, c := range cases {
		tok, err := tokenFromConfigDir(writeCreds(t, c.json), now)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v want %v", c.name, err, c.want)
			continue
		}
		if c.want == nil && tok != testToken {
			t.Errorf("%s: token mismatch", c.name)
		}
		if c.want != nil && (tok != "" || strings.Contains(err.Error(), "TESTSECRET")) {
			t.Errorf("%s: leaked token", c.name)
		}
	}
}

func TestTokenFromConfigDirFiles(t *testing.T) {
	// missing file
	if _, err := TokenFromConfigDir(t.TempDir()); !errors.Is(err, ErrNoToken) {
		t.Fatalf("missing: %v", err)
	}
	// symlink is refused
	dir := t.TempDir()
	real := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(real, []byte(creds("")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, ".credentials.json")); err != nil {
		t.Skip("no symlinks")
	}
	if tok, err := TokenFromConfigDir(dir); !errors.Is(err, ErrBadCredentials) || tok != "" {
		t.Fatalf("symlink: %q %v", tok, err)
	}
	// too big (by size), and valid JSON prefix does not matter
	big := writeCreds(t, creds(`,"pad":"`+strings.Repeat("a", maxCredentialsSize)+`"`))
	if _, err := TokenFromConfigDir(big); !errors.Is(err, ErrCredentialsTooLarge) {
		t.Fatalf("big: %v", err)
	}
	// exactly at the cap is read
	pad := maxCredentialsSize - len(creds(`,"pad":""`))
	ok := writeCreds(t, creds(`,"pad":"`+strings.Repeat("a", pad)+`"`))
	if tok, err := TokenFromConfigDir(ok); err != nil || tok != testToken {
		t.Fatalf("at cap: %v", err)
	}
	// a directory in place of the file
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, ".credentials.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := TokenFromConfigDir(d); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("dir: %v", err)
	}
}

func TestConfigDirToken(t *testing.T) {
	dir := writeCreds(t, creds(``))
	f := ConfigDirToken(func(a string) (string, bool) { return dir, a == "main" })
	if tok, err := f("main"); err != nil || tok != testToken {
		t.Fatalf("%v", err)
	}
	if _, err := f("other"); !errors.Is(err, ErrNoToken) {
		t.Fatalf("%v", err)
	}
}
