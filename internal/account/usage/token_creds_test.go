package usage

import (
	"errors"
	"strings"
	"testing"
)

func TestTokenFromCredentials(t *testing.T) {
	if tok, err := TokenFromCredentials([]byte(creds(""))); err != nil || tok != testToken {
		t.Errorf("tok=%q err=%v", tok, err)
	}
	if _, err := TokenFromCredentials([]byte(creds(`,"expiresAt":1000`))); !errors.Is(err, ErrTokenExpired) {
		t.Errorf("expired: %v", err)
	}
	if _, err := TokenFromCredentials([]byte(`nope`)); !errors.Is(err, ErrBadCredentials) {
		t.Errorf("bad: %v", err)
	}
	if _, err := TokenFromCredentials([]byte(strings.Repeat("x", maxCredentialsSize+1))); !errors.Is(err, ErrCredentialsTooLarge) {
		t.Errorf("big: %v", err)
	}
}
