package creds

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flakySource is a FileSource whose Store can be made to fail.
type flakySource struct {
	*FileSource
	failStore atomic.Bool
}

func (s *flakySource) Store(ctx context.Context, account string, f Files) error {
	if s.failStore.Load() {
		return errors.New("disk full")
	}
	return s.FileSource.Store(ctx, account, f)
}

func flakyMat(t *testing.T, cred string) (*Materializer, *flakySource, string) {
	t.Helper()
	m, src, root, _ := newMatWith(t, cred, profV1)
	fs := &flakySource{FileSource: src}
	m.Source = fs
	return m, fs, root
}

func fullResult(m *Materializer, ep TokenEndpoint) (RefreshResult, error) {
	return m.RefreshIfNeeded(ctx, "a", ep, refreshNow)
}

// The server issued new tokens but the source cannot be written and there is no
// run copy: the endpoint is never called again, and the tokens are stored as
// soon as the store works.
func TestRefreshStoreFailsNoRunCopyKeepsTokensAndNeverResends(t *testing.T) {
	m, src, root := flakyMat(t, rcred(0, oldRefresh))
	src.failStore.Store(true)
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep(), okStep(), okStep()}}
	res, err := fullResult(m, ep)
	if res.Outcome != OutcomePersistPending || err == nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if res.SentFingerprint != refreshPrint(oldRefresh) {
		t.Errorf("sent fingerprint = %q", res.SentFingerprint)
	}
	if strings.Contains(err.Error(), newAccess) || strings.Contains(err.Error(), newRefresh) {
		t.Errorf("error leaks a token: %v", err)
	}
	for i := 0; i < 3; i++ { // later passes while the store is still broken
		if res, err = fullResult(m, ep); res.Outcome != OutcomePersistPending || err == nil {
			t.Fatalf("pass %d: res=%+v err=%v", i, res, err)
		}
	}
	if ep.calls() != 1 {
		t.Fatalf("endpoint calls = %d, want 1", ep.calls())
	}
	if _, err := m.Prepare(ctx, "a"); err == nil {
		t.Error("Prepare handed out the dead refresh token")
	}
	if pend, err := m.FlushPending(ctx, "a"); !pend || err == nil {
		t.Errorf("FlushPending = %v %v", pend, err)
	}
	// the store works again
	src.failStore.Store(false)
	if pend, err := m.FlushPending(ctx, "a"); pend || err != nil {
		t.Fatalf("FlushPending = %v %v", pend, err)
	}
	got := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	if !strings.Contains(got, newAccess) || !strings.Contains(got, newRefresh) || strings.Contains(got, oldRefresh) {
		t.Errorf("source after flush: %s", got)
	}
	if res, err := fullResult(m, ep); err != nil || res.Outcome != OutcomeNotNeeded {
		t.Errorf("after the flush: res=%+v err=%v", res, err)
	}
	if ep.calls() != 1 {
		t.Errorf("endpoint calls = %d, want 1", ep.calls())
	}
}

// Store and the run copy both failing is the same case; with a run copy that
// took the tokens the source is still flushed, and Prepare/Sync flush too.
func TestRefreshPendingIsFlushedByPrepareAndSync(t *testing.T) {
	for _, via := range []string{"prepare", "sync", "refresh"} {
		t.Run(via, func(t *testing.T) {
			m, src, root := flakyMat(t, rcred(0, oldRefresh))
			dir := withRunCopy(t, m)
			src.failStore.Store(true)
			ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
			res, err := fullResult(m, ep)
			if res.Outcome != OutcomePersistPending || err == nil {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			// the run copy took the new tokens
			if !strings.Contains(mustRead(t, filepath.Join(dir, CredentialsFile)), newAccess) {
				t.Error("run copy was not written")
			}
			src.failStore.Store(false)
			switch via {
			case "prepare":
				_, err = m.Prepare(ctx, "a")
			case "sync":
				_, err = m.Sync(ctx, "a")
			case "refresh":
				var r RefreshResult
				r, err = fullResult(m, ep)
				if r.Outcome != OutcomeNotNeeded {
					t.Errorf("outcome %v", r.Outcome)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := mustRead(t, filepath.Join(root, "a", CredentialsFile)); !strings.Contains(got, newRefresh) {
				t.Errorf("source not updated via %s: %s", via, got)
			}
			if ep.calls() != 1 {
				t.Errorf("endpoint calls = %d", ep.calls())
			}
		})
	}
}

// A re-login stored meanwhile wins over the pending tokens.
func TestRefreshPendingYieldsToReLogin(t *testing.T) {
	m, src, root := flakyMat(t, rcred(0, oldRefresh))
	src.failStore.Store(true)
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	if res, _ := fullResult(m, ep); res.Outcome != OutcomePersistPending {
		t.Fatalf("res=%+v", res)
	}
	src.failStore.Store(false)
	relogin := rcred(8*time.Hour, "rt-RELOGIN-FAKE")
	mustWrite(t, filepath.Join(root, "a", CredentialsFile), relogin, 0o600)
	if pend, err := m.FlushPending(ctx, "a"); pend || err != nil {
		t.Fatalf("FlushPending = %v %v", pend, err)
	}
	if got := mustRead(t, filepath.Join(root, "a", CredentialsFile)); got != relogin {
		t.Errorf("the pending tokens overwrote a re-login: %s", got)
	}
}

// A response we cannot turn into credentials means the token may be gone: it is
// treated as lost (one retry with the same token), then relogin, and the
// endpoint is not called a third time.
func TestRefreshUnusableResponseIsLost(t *testing.T) {
	bad := func() (TokenResponse, error) { return TokenResponse{AccessToken: newAccess}, nil } // no expiry
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	ep := &fakeEP{steps: []func() (TokenResponse, error){bad, bad, okStep()}}
	res, err := fullResult(m, ep)
	if err != nil || res.Outcome != OutcomeReloginRequired || res.SentFingerprint != refreshPrint(oldRefresh) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if ep.calls() != 2 || ep.tokens[0] != oldRefresh || ep.tokens[1] != oldRefresh {
		t.Errorf("calls %v", ep.tokens)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
		t.Error("credentials changed")
	}
	// the first one bad, the retry good: stored
	m2, _, root2, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep = &fakeEP{steps: []func() (TokenResponse, error){bad, okStep()}}
	if res, err := fullResult(m2, ep); err != nil || res.Outcome != OutcomeRefreshed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !strings.Contains(mustRead(t, filepath.Join(root2, "a", CredentialsFile)), newAccess) {
		t.Error("not stored")
	}
}

// Whatever can fail on our side fails before the endpoint is called.
func TestRefreshValidatesBeforeCallingTheEndpoint(t *testing.T) {
	// a credentials file so close to the size cap that the refreshed one would not fit
	base := `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":` + "1700000000000" + `},"pad":"`
	pad := strings.Repeat("x", maxCredentialsSize-len(base)-2-3)
	m, _, root, _ := newMatWith(t, base+pad+`"}`, profV1)
	before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	res, err := fullResult(m, ep)
	if res.Outcome != OutcomeFailed || err == nil || ep.calls() != 0 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, ep.calls())
	}
	if res.SentFingerprint != "" {
		t.Errorf("nothing was sent but SentFingerprint = %q", res.SentFingerprint)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
		t.Error("credentials changed")
	}
}

func TestRefreshResultCarriesTheFingerprintOfTheTokenSent(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	dir := withRunCopy(t, m)
	// Claude Code refreshed the run copy to another refresh token that is already
	// close to expiry: Sync brings it into the source first, and that is the one sent.
	other := strings.ReplaceAll(rcred(time.Minute, "rt-CC-FAKE"), "at-OLD-FAKE", "at-CC-FAKE")
	replace(t, dir, CredentialsFile, other)
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrDeadGrant)}}
	res, err := fullResult(m, ep)
	if err != nil || res.Outcome != OutcomeReloginRequired {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if ep.tokens[0] != "rt-CC-FAKE" || res.SentFingerprint != refreshPrint("rt-CC-FAKE") || res.SentFingerprint == refreshPrint(oldRefresh) {
		t.Errorf("sent %q, fingerprint %q", ep.tokens[0], res.SentFingerprint)
	}
}

// The operator removed the login while new tokens were pending: they are dropped,
// not written back.
func TestRefreshPendingIsDroppedWhenTheLoginWasRemoved(t *testing.T) {
	m, src, root := flakyMat(t, rcred(0, oldRefresh))
	src.failStore.Store(true)
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	if res, _ := fullResult(m, ep); res.Outcome != OutcomePersistPending {
		t.Fatalf("res=%+v", res)
	}
	src.failStore.Store(false)
	if err := os.Remove(filepath.Join(root, "a", CredentialsFile)); err != nil {
		t.Fatal(err)
	}
	if pend, err := m.FlushPending(ctx, "a"); pend || err != nil {
		t.Fatalf("FlushPending = %v %v", pend, err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", CredentialsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("removed login came back: %v", err)
	}
	if ep.calls() != 1 {
		t.Errorf("endpoint calls = %d, want 1", ep.calls())
	}
}
