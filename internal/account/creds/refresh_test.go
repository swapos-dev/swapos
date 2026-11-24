package creds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var refreshNow = time.UnixMilli(1_700_000_000_000)

const (
	oldRefresh = "rt-OLD-FAKE"
	newRefresh = "rt-NEW-FAKE"
	newAccess  = "at-NEW-FAKE"
)

// rcred builds credentials with extra members that a refresh must keep.
func rcred(expiresIn time.Duration, refresh string) string {
	rt := ""
	if refresh != "" {
		rt = fmt.Sprintf(`"refreshToken":%q,`, refresh)
	}
	return fmt.Sprintf(`{"mcpOAuth":{"x":{"k":1}},"claudeAiOauth":{"accessToken":"at-OLD-FAKE",%s"expiresAt":%d,"scopes":["user:inference"],"subscriptionType":"max","rateLimitTier":"t<&>"},"organizationUuid":"org-1"}`,
		rt, refreshNow.Add(expiresIn).UnixMilli())
}

type fakeEP struct {
	mu     sync.Mutex
	steps  []func() (TokenResponse, error)
	tokens []string
}

func (f *fakeEP) Refresh(_ context.Context, rt string) (TokenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, rt)
	if len(f.steps) == 0 {
		return TokenResponse{}, errors.New("unexpected call")
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	return s()
}

func (f *fakeEP) calls() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.tokens) }

func okStep() func() (TokenResponse, error) {
	return func() (TokenResponse, error) {
		return TokenResponse{AccessToken: newAccess, RefreshToken: newRefresh, ExpiresIn: 8 * time.Hour, Scope: "user:inference user:profile"}, nil
	}
}

func errStep(err error) func() (TokenResponse, error) {
	return func() (TokenResponse, error) { return TokenResponse{}, err }
}

func refreshOut(m *Materializer, ep TokenEndpoint) (Outcome, error) {
	r, err := m.RefreshIfNeeded(ctx, "a", ep, refreshNow)
	return r.Outcome, err
}

func oauthOf(t *testing.T, raw string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// withRunCopy prepares the run dir so a run copy exists.
func withRunCopy(t *testing.T, m *Materializer) string {
	t.Helper()
	dir, err := m.Prepare(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRefreshNotNeeded(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(time.Hour, oldRefresh), profV1)
	ep := &fakeEP{}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeNotNeeded || ep.calls() != 0 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, ep.calls())
	}
}

func TestRefreshNoRefreshToken(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(time.Minute, ""), profV1)
	ep := &fakeEP{}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeNoRefreshToken || ep.calls() != 0 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, ep.calls())
	}
}

func TestRefreshNeededUpdatesSourceAndRunCopyKeepsFields(t *testing.T) {
	m, src, root, _ := newMatWith(t, rcred(5*time.Minute, oldRefresh), profV1)
	dir := withRunCopy(t, m)
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if ep.tokens[0] != oldRefresh {
		t.Errorf("sent token %q", ep.tokens[0])
	}
	srcRaw := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	runRaw := mustRead(t, filepath.Join(dir, CredentialsFile))
	if srcRaw != runRaw {
		t.Error("source and run copy differ")
	}
	v := oauthOf(t, srcRaw)
	o := v["claudeAiOauth"].(map[string]any)
	if o["accessToken"] != newAccess || o["refreshToken"] != newRefresh {
		t.Errorf("tokens not updated: %v", o)
	}
	if want := float64(refreshNow.Add(8 * time.Hour).UnixMilli()); o["expiresAt"] != want {
		t.Errorf("expiresAt = %v want %v", o["expiresAt"], want)
	}
	if sc := o["scopes"].([]any); len(sc) != 2 || sc[1] != "user:profile" {
		t.Errorf("scopes = %v", sc)
	}
	if o["subscriptionType"] != "max" || o["rateLimitTier"] != "t<&>" {
		t.Errorf("other oauth fields lost: %v", o)
	}
	if v["organizationUuid"] != "org-1" || v["mcpOAuth"] == nil {
		t.Errorf("top-level fields lost: %v", v)
	}
	if strings.Contains(srcRaw, "\\u003c") || !strings.Contains(srcRaw, "t<&>") {
		t.Error("HTML escaping changed a preserved value")
	}
	fi, err := os.Stat(filepath.Join(dir, CredentialsFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("run copy mode: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", CredentialsFile+prevSuffix)); err != nil {
		t.Error("source did not keep the previous copy")
	}
	if got, _ := src.Load(ctx, "a"); len(got) != 2 {
		t.Errorf("profile lost: %v", got)
	}
	// no lock dirs are left behind
	for _, p := range []string{filepath.Join(dir, ccRefreshLock), dir + ccDirLockSfx} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("lock dir %s left behind", p)
		}
	}
}

func TestRefreshWithoutRunCopyUpdatesSourceOnly(t *testing.T) {
	m, _, root, run := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if !strings.Contains(mustRead(t, filepath.Join(root, "a", CredentialsFile)), newAccess) {
		t.Error("source not updated")
	}
	if _, err := os.Stat(run); err == nil {
		t.Error("run dir was created")
	}
}

func TestRefreshKeepsRefreshTokenWhenNotReturned(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep := &fakeEP{steps: []func() (TokenResponse, error){func() (TokenResponse, error) {
		return TokenResponse{AccessToken: newAccess, ExpiresIn: time.Hour}, nil
	}}}
	if out, err := refreshOut(m, ep); err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	o := oauthOf(t, mustRead(t, filepath.Join(root, "a", CredentialsFile)))["claudeAiOauth"].(map[string]any)
	if o["refreshToken"] != oldRefresh || o["scopes"].([]any)[0] != "user:inference" {
		t.Errorf("fields not kept: %v", o)
	}
}

func TestRefreshDeadGrant(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrDeadGrant)}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeReloginRequired {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
		t.Error("credentials changed")
	}
}

func TestRefreshLostResponseRetriesOnceWithSameToken(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrLostResponse), okStep()}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if ep.calls() != 2 || ep.tokens[0] != oldRefresh || ep.tokens[1] != oldRefresh {
		t.Errorf("tokens sent: %v", ep.tokens)
	}
	if !strings.Contains(mustRead(t, filepath.Join(root, "a", CredentialsFile)), newAccess) {
		t.Error("not stored")
	}
}

func TestRefreshLostResponseTwiceNoThirdCall(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrLostResponse), errStep(ErrLostResponse), okStep()}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeReloginRequired {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if ep.calls() != 2 {
		t.Errorf("calls = %d, want 2", ep.calls())
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
		t.Error("credentials changed")
	}
}

func TestRefreshLostThenOtherErrorIsRelogin(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrLostResponse), errStep(ErrTokenTransport)}}
	if out, err := refreshOut(m, ep); err != nil || out != OutcomeReloginRequired {
		t.Fatalf("out=%v err=%v", out, err)
	}
}

func TestRefreshGenericErrorKeepsCredentials(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrTokenTransport)}}
	out, err := refreshOut(m, ep)
	if !errors.Is(err, ErrTokenTransport) || out != OutcomeFailed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if ep.calls() != 1 {
		t.Errorf("calls = %d", ep.calls())
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
		t.Error("credentials changed")
	}
}

func TestRefreshSyncsNewerRunCopyFirst(t *testing.T) {
	m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	dir := withRunCopy(t, m)
	// Claude Code refreshed the run copy
	fresh := strings.ReplaceAll(rcred(8*time.Hour, newRefresh), "at-OLD-FAKE", "at-CC-FAKE")
	replace(t, dir, CredentialsFile, fresh)
	ep := &fakeEP{}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeNotNeeded || ep.calls() != 0 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, ep.calls())
	}
	if got := mustRead(t, filepath.Join(root, "a", CredentialsFile)); got != fresh {
		t.Error("run copy was not synced to the source first")
	}
}

func TestRefreshBusyLockDir(t *testing.T) {
	for _, lock := range []string{"inner", "outer"} {
		t.Run(lock, func(t *testing.T) {
			m, _, root, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
			dir := withRunCopy(t, m)
			p := filepath.Join(dir, ccRefreshLock)
			if lock == "outer" {
				p = dir + ccDirLockSfx
			}
			mustMkdir(t, p, 0o700)
			before := mustRead(t, filepath.Join(root, "a", CredentialsFile))
			ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
			out, err := refreshOut(m, ep)
			if err != nil || out != OutcomeBusy || ep.calls() != 0 {
				t.Fatalf("out=%v err=%v calls=%d", out, err, ep.calls())
			}
			if _, err := os.Stat(p); err != nil {
				t.Error("somebody else's lock dir was removed")
			}
			other := dir + ccDirLockSfx
			if lock == "outer" {
				other = filepath.Join(dir, ccRefreshLock)
			}
			if _, err := os.Stat(other); err == nil {
				t.Error("the other lock dir was left behind")
			}
			if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != before {
				t.Error("credentials changed")
			}
		})
	}
}

func TestRefreshTakesOverStaleLockDir(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	dir := withRunCopy(t, m)
	p := filepath.Join(dir, ccRefreshLock)
	mustMkdir(t, p, 0o700)
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	ep := &fakeEP{steps: []func() (TokenResponse, error){okStep()}}
	out, err := refreshOut(m, ep)
	if err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if _, err := os.Lstat(p); err == nil {
		t.Error("lock dir left behind")
	}
}

func TestRefreshHoldsLockDirsDuringCall(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	dir := withRunCopy(t, m)
	ep := &fakeEP{steps: []func() (TokenResponse, error){func() (TokenResponse, error) {
		for _, p := range []string{filepath.Join(dir, ccRefreshLock), dir + ccDirLockSfx} {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("lock dir %s not held during the call", p)
			}
		}
		return okStep()()
	}}}
	if out, err := refreshOut(m, ep); err != nil || out != OutcomeRefreshed {
		t.Fatalf("out=%v err=%v", out, err)
	}
}

func TestRefreshBlocksPrepareDuringCall(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	withRunCopy(t, m)
	inCall, release := make(chan struct{}), make(chan struct{})
	ep := &fakeEP{steps: []func() (TokenResponse, error){func() (TokenResponse, error) {
		close(inCall)
		<-release
		return okStep()()
	}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = refreshOut(m, ep)
	}()
	<-inCall
	prepared := make(chan string)
	go func() {
		dir, _ := m.Prepare(ctx, "a")
		prepared <- mustRead(t, filepath.Join(dir, CredentialsFile))
	}()
	select {
	case <-prepared:
		t.Fatal("Prepare ran while the refresh held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-done
	if got := <-prepared; !strings.Contains(got, newAccess) {
		t.Error("Prepare did not see the refreshed token")
	}
}

func TestRefreshErrorsHaveNoTokens(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(0, oldRefresh), profV1)
	ep := &fakeEP{steps: []func() (TokenResponse, error){errStep(ErrTokenStatus)}}
	_, err := refreshOut(m, ep)
	if err == nil || strings.Contains(err.Error(), oldRefresh) || strings.Contains(err.Error(), "at-OLD") {
		t.Errorf("err = %v", err)
	}
	if s := fmt.Sprintf("%v %+v %#v", TokenResponse{AccessToken: newAccess}, TokenResponse{RefreshToken: newRefresh}, TokenResponse{AccessToken: newAccess}); strings.Contains(s, "FAKE") {
		t.Errorf("TokenResponse prints tokens: %s", s)
	}
}

// applyRefresh keeps unknown members and does not HTML-escape them.
func TestApplyRefreshKeepsRawValues(t *testing.T) {
	top, oauth, err := splitCredentials([]byte(rcred(0, "x")))
	if err != nil {
		t.Fatal(err)
	}
	b, err := applyRefresh(top, oauth, TokenResponse{AccessToken: "a", ExpiresIn: time.Hour}, refreshNow)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"rateLimitTier":"t<&>"`) || !strings.Contains(string(b), `"mcpOAuth":{"x":{"k":1}}`) {
		t.Errorf("raw values changed: %s", b)
	}
	if _, err := applyRefresh(top, oauth, TokenResponse{AccessToken: "a"}, refreshNow); err == nil {
		t.Error("a response without expires_in was accepted")
	}
}

func TestInspect(t *testing.T) {
	m, _, _, _ := newMatWith(t, rcred(time.Hour, oldRefresh), profV1)
	ti, err := m.Inspect(ctx, "a")
	if err != nil || !ti.HasRefresh || len(ti.RefreshPrint) != 64 || strings.Contains(ti.RefreshPrint, "rt-") {
		t.Fatalf("%+v %v", ti, err)
	}
	if !ti.ExpiresAt.Equal(refreshNow.Add(time.Hour)) {
		t.Errorf("expiry %v", ti.ExpiresAt)
	}
	m2, _, _, _ := newMatWith(t, rcred(time.Hour, ""), profV1)
	if ti, err := m2.Inspect(ctx, "a"); err != nil || ti.HasRefresh || ti.RefreshPrint != "" {
		t.Errorf("%+v %v", ti, err)
	}
}
