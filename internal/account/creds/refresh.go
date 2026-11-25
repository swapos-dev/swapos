package creds

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strings"
	"time"
)

// Outcome is the result of Materializer.RefreshIfNeeded.
type Outcome string

// Outcomes of RefreshIfNeeded (ADR-0013).
const (
	OutcomeNotNeeded       Outcome = "not_needed"       // the access token is good for more than RefreshWindow
	OutcomeNoRefreshToken  Outcome = "no_refresh_token" // nothing to refresh with (a setup token)
	OutcomeBusy            Outcome = "busy"             // a Claude Code lock dir is held; nothing was done
	OutcomeRefreshed       Outcome = "refreshed"        // new tokens are stored
	OutcomeReloginRequired Outcome = "relogin_required" // the login is dead (or may be, after a lost response)
	OutcomeFailed          Outcome = "error"            // the credentials are unchanged; see the error
	// OutcomePersistPending: the server issued new tokens but they could not be
	// stored. They are kept in memory and stored on the next call (FlushPending,
	// RefreshIfNeeded, Prepare, Sync); the old refresh token is dead.
	OutcomePersistPending Outcome = "persist_pending"
)

const (
	// RefreshWindow: tokens that expire within this are refreshed.
	RefreshWindow = 15 * time.Minute
	// refreshBudget is the window from the first send in which the one retry
	// after a lost response must happen: the replaced refresh token is
	// accepted again for 30 s, never later.
	refreshBudget = 30 * time.Second
	// firstAttemptMax leaves room for the retry inside refreshBudget.
	firstAttemptMax = 15 * time.Second
	// lockStale: a Claude Code lock dir older than this is taken over.
	lockStale = 60 * time.Second
	// persistTimeout bounds writing the new tokens; it is not tied to the
	// caller's context, because the old refresh token is gone by then.
	persistTimeout = 10 * time.Second

	ccRefreshLock = ".oauth_refresh.lock" // inside the config dir
	ccDirLockSfx  = ".lock"               // next to the config dir
)

// nowFn is replaceable in tests.
var nowFn = time.Now

// maxExpiryAhead bounds expiresAt of a credentials file a job wrote: a real
// refresh gives hours; a far-future value would make every later "is it newer"
// comparison favour the job's file.
const maxExpiryAhead = 30 * 24 * time.Hour

// oauthTokenKeys are the claudeAiOauth members a refresh changes; every other
// member (and every top-level member besides claudeAiOauth) is identity.
var oauthTokenKeys = map[string]bool{"accessToken": true, "refreshToken": true, "expiresAt": true, "scopes": true}

// checkRefresh decides whether run (credentials a job left in the run copy) may
// replace stored (the source's login): it must be the same login refreshed. Every
// identity member present in stored (top level except claudeAiOauth, and the
// claudeAiOauth members that are not token fields) must be present and equal in
// run, and expiresAt must be later than stored's and at most 30 days from now.
// Otherwise ErrInsecure: the source is kept and the event is counted. A stored file
// that cannot be parsed is not a baseline, so run is accepted (validateFile ran).
func checkRefresh(stored, run []byte, now time.Time) error {
	sTop, sOauth, err := splitCredentials(stored)
	if err != nil {
		return nil
	}
	rTop, rOauth, err := splitCredentials(run)
	if err != nil {
		return fmt.Errorf("%w: run credentials are not a credentials file", ErrInsecure)
	}
	for k, v := range sTop {
		if k == "claudeAiOauth" {
			continue
		}
		if rv, ok := rTop[k]; !ok || !bytes.Equal(rv, v) {
			return fmt.Errorf("%w: run credentials change %q: not a refresh of the stored login", ErrInsecure, k)
		}
	}
	for k, v := range sOauth {
		if oauthTokenKeys[k] {
			continue
		}
		if rv, ok := rOauth[k]; !ok || !bytes.Equal(rv, v) {
			return fmt.Errorf("%w: run credentials change %q: not a refresh of the stored login", ErrInsecure, k)
		}
	}
	rexp, ok := oauthExpiry(rOauth)
	if !ok {
		return fmt.Errorf("%w: run credentials have no valid expiresAt", ErrInsecure)
	}
	if sexp, ok := oauthExpiry(sOauth); ok && !rexp.After(sexp) {
		return fmt.Errorf("%w: run credentials expire no later than the stored login", ErrInsecure)
	}
	if rexp.After(now.Add(maxExpiryAhead)) {
		return fmt.Errorf("%w: run credentials expire more than 30 days ahead", ErrInsecure)
	}
	return nil
}

// ErrNoCredentials means the source has no credentials file for the account.
var ErrNoCredentials = errors.New("creds: account has no credentials")

// TokenInfo is what the source holds about an account's OAuth login, without
// the tokens.
type TokenInfo struct {
	ExpiresAt    time.Time // zero: not reported
	HasRefresh   bool
	RefreshPrint string // hex SHA-256 of the refresh token; "" without one
}

// Inspect reads the account's credentials from the source and reports expiry
// and refresh-token fingerprint. It takes no lock and touches nothing.
func (m *Materializer) Inspect(ctx context.Context, account string) (TokenInfo, error) {
	if err := ValidAccount(account); err != nil {
		return TokenInfo{}, err
	}
	if m.Source == nil {
		return TokenInfo{}, errors.New("creds: no credential source")
	}
	src, err := m.Source.Load(ctx, account)
	if err != nil {
		return TokenInfo{}, err
	}
	raw, ok := src[CredentialsFile]
	if !ok {
		return TokenInfo{}, ErrNoCredentials
	}
	_, oauth, err := splitCredentials(raw)
	if err != nil {
		return TokenInfo{}, err
	}
	var ti TokenInfo
	if exp, ok := oauthExpiry(oauth); ok {
		ti.ExpiresAt = exp
	}
	if rt := oauthString(oauth, "refreshToken"); rt != "" {
		ti.HasRefresh = true
		ti.RefreshPrint = refreshPrint(rt)
	}
	return ti, nil
}

// splitCredentials decodes a credentials file into its top-level members and
// the members of claudeAiOauth, keeping every value as raw JSON.
func splitCredentials(b []byte) (top, oauth map[string]json.RawMessage, err error) {
	bad := fmt.Errorf("%w: %s is not usable", ErrBadFile, CredentialsFile)
	if json.Unmarshal(b, &top) != nil || top == nil {
		return nil, nil, bad
	}
	raw, ok := top["claudeAiOauth"]
	if !ok || json.Unmarshal(raw, &oauth) != nil || oauth == nil {
		return nil, nil, bad
	}
	return top, oauth, nil
}

func oauthString(o map[string]json.RawMessage, key string) string {
	var s string
	if raw, ok := o[key]; ok && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func oauthExpiry(o map[string]json.RawMessage) (time.Time, bool) {
	raw, ok := o["expiresAt"]
	if !ok {
		return time.Time{}, false
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil || !(f > 0) {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(f)), true
}

// encodeCredentials marshals top without HTML escaping. Key order inside the
// two objects is alphabetical (encoding/json); every value is kept byte for
// byte as raw JSON.
func encodeCredentials(top map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(top); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// RefreshIfNeeded refreshes the account's OAuth tokens when the access token
// expires within RefreshWindow (ADR-0013). Everything happens under the
// account's lock, so Prepare, Sync and Remove wait for it, and a job cannot
// start with the old token.
//
// The caller must make sure no job process runs on the account and none is about
// to start (the pool does); the Claude Code lock directories taken here only
// guard against a stray process.
//
// Order: Sync run dir to source first (a token Claude Code refreshed is never
// overwritten by an older one); load the source credentials; stop with
// OutcomeNotNeeded or OutcomeNoRefreshToken; take Claude Code's lock dirs in
// the run area (OutcomeBusy when one is held and younger than 60 s; an older
// one is stale and is taken over); call ep; on ErrLostResponse retry once with the
// same refresh token, all within 30 s of the first send; store the result in the
// source and in the run copy (when there is one).
//
// Only claudeAiOauth.accessToken, refreshToken (when returned), expiresAt and
// scopes (when returned) change; every other member is kept as it was, with
// keys sorted. ErrDeadGrant, or a lost response that the retry did not fix (this
// includes any answer after the request was written that does not prove the token
// was left alone, and a response that cannot be turned into credentials), give
// OutcomeReloginRequired and a nil error. Any other failure gives OutcomeFailed
// and an error; the credentials are then unchanged and the token was not used up.
// Whatever can fail on our side is checked before the endpoint is called. After
// OutcomeRefreshed the error may still be non-nil: the source is updated but the
// run copy could not be (Prepare restores it from the source).
//
// If the endpoint returned tokens but the source could not be written, the
// result is OutcomePersistPending with an error: the new credentials stay in
// memory, the endpoint is not called for this account again, and every later
// RefreshIfNeeded, FlushPending, Prepare and Sync stores them first. The result's
// SentFingerprint names the token that was sent, for the caller to block.
//
// The call holds the lock for at most about 40 s. Errors never contain tokens.
func (m *Materializer) RefreshIfNeeded(ctx context.Context, account string, ep TokenEndpoint, now time.Time) (RefreshResult, error) {
	res := RefreshResult{Outcome: OutcomeFailed}
	fail := func(err error) (RefreshResult, error) { return res, err }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := ValidAccount(account); err != nil {
		return fail(err)
	}
	if m.Source == nil {
		return fail(errors.New("creds: no credential source"))
	}
	if ep == nil {
		return fail(errors.New("creds: no token endpoint"))
	}
	defer m.lock(account)()

	// Tokens the server already issued come first; the endpoint is not called
	// while they are unsaved (the old refresh token is dead).
	if pend, err := m.flushLocked(ctx, account); pend {
		res.Outcome = OutcomePersistPending
		return res, err
	}
	if out := m.syncLocked(ctx, account); len(out.errs) > 0 {
		// A run copy that cannot be reconciled might hold a newer login.
		return fail(fmt.Errorf("creds: sync before refresh: %w", out.err()))
	}
	src, err := m.Source.Load(ctx, account)
	if err != nil {
		return fail(err)
	}
	raw, ok := src[CredentialsFile]
	if !ok {
		return fail(ErrNoCredentials)
	}
	top, oauth, err := splitCredentials(raw)
	if err != nil {
		return fail(err)
	}
	exp, hasExp := oauthExpiry(oauth)
	if !hasExp || exp.After(now.Add(RefreshWindow)) {
		res.Outcome = OutcomeNotNeeded // no expiry reported: left alone
		return res, nil
	}
	refreshToken := oauthString(oauth, "refreshToken")
	if refreshToken == "" {
		res.Outcome = OutcomeNoRefreshToken
		return res, nil
	}
	// Everything that can fail on our side must fail now, before the endpoint
	// consumes the token: build the result once from a dummy response.
	if _, err := applyRefresh(top, oauth, TokenResponse{AccessToken: "x", RefreshToken: "y", ExpiresIn: time.Hour, Scope: "x"}, now); err != nil {
		return fail(err)
	}

	// The run area, when it exists: Claude Code's lock dirs and the run copy.
	// ac is <run>/<account>, ar its config/ (the CLAUDE_CONFIG_DIR).
	job := m.jobUIDOf(account)
	var ac, ar *os.Root
	if r, err := m.openRunRoot(false); err == nil {
		defer r.Close()
		if a, c, err := m.openAccount(r, account, false, job); err == nil {
			ac, ar = a, c
			defer ac.Close()
			defer ar.Close()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	hasRunCopy := false
	if ar != nil {
		if _, err := readInJob(ar, m.ConfigDir(account), CredentialsFile, job); err == nil {
			hasRunCopy = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
		release, busy, err := takeCCLocks(ac, ar, time.Now())
		if err != nil {
			return fail(err)
		}
		if busy {
			res.Outcome = OutcomeBusy
			return res, nil
		}
		defer release()
	}

	// From here on the refresh token may be used up: the caller records which
	// one it was.
	res.SentFingerprint = refreshPrint(refreshToken)
	newRaw, err := refreshOnce(ctx, ep, refreshToken, func(tr TokenResponse) ([]byte, error) {
		return applyRefresh(top, oauth, tr, now)
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrDeadGrant), errors.Is(err, ErrLostResponse):
		res.Outcome = OutcomeReloginRequired
		return res, nil
	default:
		return fail(err) // 4xx OAuth error or not sent: the token is intact
	}

	// The old refresh token is replaced for good now: persist whatever happens
	// to the caller's context.
	storeErr := m.storeRetry(ctx, account, newRaw)
	var errs []error
	if hasRunCopy {
		if err := writeInOwner(ar, CredentialsFile, newRaw, job); err != nil {
			errs = append(errs, fmt.Errorf("creds: write run copy %s: %w", account, unwrapPath(err)))
		}
	}
	if storeErr != nil {
		// Neither side may be trusted to survive a reboot or restart without the
		// source: keep the bytes and store them first thing next time. The
		// endpoint is not called again for this login.
		m.setPending(account, newRaw, res.SentFingerprint)
		res.Outcome = OutcomePersistPending
		return res, errors.Join(append(errs, fmt.Errorf("creds: store refreshed credentials: %w", storeErr))...)
	}
	res.Outcome = OutcomeRefreshed
	return res, errors.Join(errs...)
}

// RefreshResult is what RefreshIfNeeded did. SentFingerprint is the SHA-256 (hex)
// of the refresh token that was, or may have been, sent to the endpoint ("" when
// nothing was sent); the pool records it as dead after relogin_required or
// persist_pending.
type RefreshResult struct {
	Outcome         Outcome
	SentFingerprint string
}

func refreshPrint(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

type pendingCreds struct {
	raw      []byte
	oldPrint string // fingerprint of the refresh token that was replaced
}

func (m *Materializer) setPending(account string, raw []byte, oldPrint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pend == nil {
		m.pend = map[string]*pendingCreds{}
	}
	m.pend[account] = &pendingCreds{raw: bytes.Clone(raw), oldPrint: oldPrint}
}

// storeRetry stores the credentials in the source, up to 3 tries, independent of
// the caller's context (the old refresh token is gone).
func (m *Materializer) storeRetry(ctx context.Context, account string, raw []byte) error {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	var err error
	for try := 0; try < 3; try++ {
		if err = m.Source.Store(pctx, account, Files{CredentialsFile: raw}); err == nil || pctx.Err() != nil {
			break
		}
	}
	return err
}

// FlushPending stores credentials that an earlier refresh obtained but could
// not store, without calling the endpoint. pending is true while they are still
// unsaved. Cheap (a map lookup) when nothing is pending.
func (m *Materializer) FlushPending(ctx context.Context, account string) (pending bool, err error) {
	if err := ValidAccount(account); err != nil {
		return false, err
	}
	defer m.lock(account)()
	return m.flushLocked(ctx, account)
}

// flushLocked tries to store the pending credentials of an account. They are
// dropped when the source meanwhile holds another login (a re-login) or already
// holds them. When the source is stored, the run copy is updated too, if there is
// one; a failure of that is returned with pending false.
func (m *Materializer) flushLocked(ctx context.Context, account string) (bool, error) {
	m.mu.Lock()
	p := m.pend[account]
	m.mu.Unlock()
	if p == nil {
		return false, nil
	}
	drop := func() {
		m.mu.Lock()
		delete(m.pend, account)
		m.mu.Unlock()
	}
	if m.Source == nil {
		return true, errors.New("creds: no credential source")
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	src, err := m.Source.Load(lctx, account)
	cancel()
	if err != nil {
		return true, fmt.Errorf("creds: persist pending credentials: %w", err)
	}
	cur, ok := src[CredentialsFile]
	if !ok {
		drop() // the operator removed the login: do not bring it back
		return false, nil
	}
	if bytes.Equal(cur, p.raw) {
		drop()
		return false, nil
	}
	if _, o, err := splitCredentials(cur); err == nil && refreshPrint(oauthString(o, "refreshToken")) != p.oldPrint {
		drop() // somebody stored another login: it wins
		return false, nil
	}
	if err := m.storeRetry(ctx, account, p.raw); err != nil {
		return true, fmt.Errorf("creds: persist pending credentials: %w", err)
	}
	drop()
	if err := m.writeRunCopy(account, p.raw); err != nil {
		return false, err
	}
	return false, nil
}

// writeRunCopy replaces the run copy of the credentials when there is one.
func (m *Materializer) writeRunCopy(account string, raw []byte) error {
	rr, err := m.openRunRoot(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer rr.Close()
	job := m.jobUIDOf(account)
	ac, ar, err := m.openAccount(rr, account, false, job)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer ac.Close()
	defer ar.Close()
	if _, err := readInJob(ar, m.ConfigDir(account), CredentialsFile, job); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := writeInOwner(ar, CredentialsFile, raw, job); err != nil {
		return fmt.Errorf("creds: write run copy %s: %w", account, unwrapPath(err))
	}
	return nil
}

// refreshOnce calls ep and, after a lost response, once more with the same
// token. Both calls fall within refreshBudget of the first send. build turns a
// response into the new credentials file; a response it cannot use counts as
// lost (the token may be consumed), so it is retried once like any lost
// response. It returns the new credentials file.
func refreshOnce(ctx context.Context, ep TokenEndpoint, refreshToken string, build func(TokenResponse) ([]byte, error)) ([]byte, error) {
	rctx, cancel := context.WithTimeout(ctx, refreshBudget)
	defer cancel()
	attempt := func(actx context.Context) ([]byte, error) {
		tr, err := ep.Refresh(actx, refreshToken)
		if err != nil {
			return nil, err
		}
		raw, err := build(tr)
		if err != nil {
			return nil, ErrLostResponse
		}
		return raw, nil
	}
	actx, acancel := context.WithTimeout(rctx, firstAttemptMax)
	raw, err := attempt(actx)
	acancel()
	if err == nil || errors.Is(err, ErrDeadGrant) {
		return raw, err
	}
	if !errors.Is(err, ErrLostResponse) {
		return nil, err
	}
	if rctx.Err() != nil {
		return nil, ErrLostResponse
	}
	raw, err = attempt(rctx)
	if err == nil || errors.Is(err, ErrDeadGrant) {
		return raw, err
	}
	// A second failure of any kind: the token may be consumed and must not be
	// sent again later.
	return nil, ErrLostResponse
}

// applyRefresh puts the new tokens into the credentials and validates the result.
// The maps passed in are not modified.
func applyRefresh(top, oauth map[string]json.RawMessage, tr TokenResponse, now time.Time) ([]byte, error) {
	top, oauth = maps.Clone(top), maps.Clone(oauth)
	if tr.AccessToken == "" || tr.ExpiresIn <= 0 {
		return nil, fmt.Errorf("%w: incomplete token response", ErrBadFile)
	}
	set := func(key string, v any) error {
		b, err := marshalNoEscape(v)
		if err != nil {
			return err
		}
		oauth[key] = b
		return nil
	}
	if err := set("accessToken", tr.AccessToken); err != nil {
		return nil, err
	}
	if tr.RefreshToken != "" {
		if err := set("refreshToken", tr.RefreshToken); err != nil {
			return nil, err
		}
	}
	if err := set("expiresAt", now.Add(tr.ExpiresIn).UnixMilli()); err != nil {
		return nil, err
	}
	if scopes := strings.Fields(tr.Scope); len(scopes) > 0 {
		if err := set("scopes", scopes); err != nil {
			return nil, err
		}
	}
	ob, err := marshalNoEscape(oauth)
	if err != nil {
		return nil, err
	}
	top["claudeAiOauth"] = ob
	out, err := encodeCredentials(top)
	if err != nil {
		return nil, err
	}
	if err := validateFile(CredentialsFile, out); err != nil {
		return nil, err
	}
	return out, nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// takeCCLocks makes Claude Code's own lock directories (mkdir based): the
// refresh lock inside the config dir (<account>/config/.oauth_refresh.lock) and
// "config.lock" next to it in the account dir (<account>/config.lock), ADR-0014.
// busy is true when one is held by someone else and is younger than lockStale;
// an older one is stale and is taken over. release removes the ones made here.
func takeCCLocks(ac, ar *os.Root, now time.Time) (release func(), busy bool, err error) {
	var held []func()
	releaseAll := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	for _, l := range []struct {
		root *os.Root
		name string
	}{{ar, ccRefreshLock}, {ac, configName + ccDirLockSfx}} {
		rel, ok, err := mkLock(l.root, l.name, now)
		if err != nil {
			releaseAll()
			return nil, false, err
		}
		if !ok {
			releaseAll()
			return nil, true, nil
		}
		held = append(held, rel)
	}
	return releaseAll, false, nil
}

// mkLock makes one lock directory. A directory older than lockStale is taken
// over (removed, then made again).
//
// Known limit, kept on purpose: between removing a stale directory and making
// our own, a Claude Code process can take the lock itself, and we would then
// hold a directory it also believes it holds. Mkdir is atomic, so only one of the
// two makes it, but a holder that removes "its" stale directory later can take
// ours away; proper-lockfile (what Claude Code uses) has the same race. The
// window is the two calls; the real guard is that the pool refreshes only idle
// accounts and holds the account lock, so no Claude Code process of ours is
// running. It is documented in docs/accounts.md.
func mkLock(r *os.Root, name string, now time.Time) (func(), bool, error) {
	rel := func() { _ = r.Remove(name) }
	for try := 0; try < 2; try++ {
		err := r.Mkdir(name, 0o700)
		if err == nil {
			return rel, true, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, false, fmt.Errorf("creds: lock dir: %w", unwrapPath(err))
		}
		fi, err := r.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // released meanwhile
		}
		if err != nil {
			return nil, false, fmt.Errorf("creds: lock dir: %w", unwrapPath(err))
		}
		if !fi.IsDir() || now.Sub(fi.ModTime()) < lockStale {
			return nil, false, nil // held (or not ours to judge): busy
		}
		if err := r.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil // not empty or not removable: treat as held
		}
	}
	return nil, false, nil
}
