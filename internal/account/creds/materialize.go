package creds

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// DefaultRunDir is where Materializer puts config dirs when RunDir is empty.
const DefaultRunDir = "/run/swapos/accounts"

// Materializer builds a CLAUDE_CONFIG_DIR per account under RunDir (tmpfs) from
// Source, and copies Claude Code's in-place token refreshes back to Source.
//
// Rules, per file (the two files never block each other):
//   - A run-dir file that differs from the source is stored back, unless it is
//     invalid (credentials: object with claudeAiOauth.accessToken; profile: JSON
//     object) or the identity pin rejects it.
//   - Credentials: when both sides have one and they differ, the later
//     claudeAiOauth.expiresAt wins; the run dir wins on a tie or when either side
//     lacks expiresAt. So an operator re-login in the source is picked up by
//     Prepare, and a stale run dir never overwrites it in Sync.
//   - Identity pin: if the source profile has oauthAccount.accountUuid, a sync
//     whose run-dir profile has another (or no) accountUuid stores neither file
//     (ErrIdentity): a job cannot swap another account's login into this one.
//
// Remove and the final Sync MUST run only after the claude process of that
// account has exited: SwapOS' mutex serialises its own calls, not Claude Code's
// in-place writes, so a token refreshed after the last Sync would be lost.
type Materializer struct {
	RunDir       string // default DefaultRunDir
	Source       Source
	RequireTmpfs bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// pend holds refreshed credentials that could not be stored (see
	// RefreshIfNeeded); guarded by mu, used under the account's lock.
	pend map[string]*pendingCreds

	// fsCheck replaces onTmpfs in tests.
	fsCheck func(string) (bool, error)
}

func (m *Materializer) runDir() string {
	if m.RunDir == "" {
		return DefaultRunDir
	}
	return filepath.Clean(m.RunDir)
}

// ConfigDir returns <RunDir>/<account>; it matches claude.AccountPicker.ConfigDir.
func (m *Materializer) ConfigDir(account string) string {
	return filepath.Join(m.runDir(), account)
}

func (m *Materializer) lock(account string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l := m.locks[account]
	if l == nil {
		l = new(sync.Mutex)
		m.locks[account] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (m *Materializer) checkTmpfs(dir string) error {
	if !m.RequireTmpfs {
		return nil
	}
	check := m.fsCheck
	if check == nil {
		check = onTmpfs
	}
	ok, err := check(dir)
	if err != nil {
		return fmt.Errorf("creds: cannot verify tmpfs for %s: %w", dir, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrTmpfs, dir)
	}
	return nil
}

// openRunRoot opens (and with create makes) RunDir. When it has to create the
// directory, the nearest existing ancestor is checked for tmpfs first so nothing
// is created on the wrong filesystem; a RunDir created here is removed again
// if the check on it fails.
func (m *Materializer) openRunRoot(create bool) (*os.Root, error) {
	rd := m.runDir()
	_, lerr := os.Lstat(rd)
	creating := create && errors.Is(lerr, fs.ErrNotExist)
	if creating {
		anc := rd
		for {
			if _, err := os.Lstat(anc); err == nil {
				break
			}
			parent := filepath.Dir(anc)
			if parent == anc {
				break
			}
			anc = parent
		}
		if err := m.checkTmpfs(anc); err != nil {
			return nil, err
		}
	}
	r, err := openBase(rd, create)
	if err != nil {
		return nil, err
	}
	if err := m.checkTmpfs(rd); err != nil {
		_ = r.Close()
		if creating {
			_ = os.Remove(rd)
		}
		return nil, err
	}
	return r, nil
}

// runState is what a run dir holds, read file by file.
type runState struct {
	files    Files
	insecure map[string]error // ErrInsecure per file
	bad      map[string]error // too large per file
}

// readRun reads the allowlisted run-dir files. Only unexpected I/O errors are
// returned; per-file policy problems are recorded in the state.
func readRun(ar *os.Root, display string) (runState, error) {
	rs := runState{files: Files{}, insecure: map[string]error{}, bad: map[string]error{}}
	for _, name := range allNames {
		b, err := readIn(ar, display, name)
		switch {
		case err == nil:
			rs.files[name] = b
		case errors.Is(err, fs.ErrNotExist):
		case errors.Is(err, ErrInsecure):
			rs.insecure[name] = err
		case errors.Is(err, ErrBadFile):
			rs.bad[name] = err
		default:
			return rs, err
		}
	}
	return rs, nil
}

type result struct {
	toRun, toSrc Files
	errs         []error
	credsSafe    bool // run-dir credentials are absent, unreadable, equal, superseded or (once stored) saved
	credsPending bool // credentials are in toSrc: safe only after a successful Store
}

// plan decides what moves where. src may be empty. With prepare, files missing
// from the run dir are restored from the source.
func plan(src Files, rs runState, prepare bool) result {
	r := result{toRun: Files{}, toSrc: Files{}}
	sc, sok := src[CredentialsFile]
	rc, rok := rs.files[CredentialsFile]
	if sok && rok && !bytes.Equal(sc, rc) && newer(sc, rc) {
		// the source holds a newer login (operator re-login): it wins
		r.credsSafe = true
		if prepare {
			r.toRun[CredentialsFile] = sc
			if p, ok := src[ProfileFile]; ok {
				if cur, has := rs.files[ProfileFile]; !has || !bytes.Equal(cur, p) {
					r.toRun[ProfileFile] = p
				}
			}
		}
		return r
	}
	for _, name := range allNames {
		if e, ok := rs.insecure[name]; ok {
			r.errs = append(r.errs, e)
			continue
		}
		if e, ok := rs.bad[name]; ok {
			r.errs = append(r.errs, e)
			continue
		}
		cur, has := rs.files[name]
		s, shas := src[name]
		switch {
		case !has:
			if prepare && shas {
				r.toRun[name] = s
			}
		case shas && bytes.Equal(cur, s):
		default:
			if err := validateFile(name, cur); err != nil {
				if prepare && name == ProfileFile && shas {
					r.toRun[name] = s // a broken profile is restored; a broken token never is
					continue
				}
				r.errs = append(r.errs, fmt.Errorf("run dir: %w", err))
				continue
			}
			r.toSrc[name] = cur
		}
	}
	if len(r.toSrc) > 0 {
		if want := profileUUID(src[ProfileFile]); want != "" && profileUUID(rs.files[ProfileFile]) != want {
			r.errs = append(r.errs, ErrIdentity)
			r.toSrc = Files{}
		}
	}
	_, ins := rs.insecure[CredentialsFile]
	_, big := rs.bad[CredentialsFile]
	_, pending := r.toSrc[CredentialsFile]
	switch {
	case ins:
		r.credsSafe = true // unreadable: cannot be trusted anyway
	case big:
	case !rok:
		r.credsSafe = true
	case sok && bytes.Equal(sc, rc):
		r.credsSafe = true
	case pending:
		r.credsPending = true
	}
	return r
}

// Prepare creates the account's config dir and returns its path. Idempotent.
// Files are handled independently: an error on one does not stop the other.
// A dir this call created is removed again when it fails and is still empty
// (an empty dir would make the account look prepared); a dir that existed
// before, or holds any file, is left alone.
func (m *Materializer) Prepare(ctx context.Context, account string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := ValidAccount(account); err != nil {
		return "", err
	}
	if m.Source == nil {
		return "", errors.New("creds: no credential source")
	}
	defer m.lock(account)()
	return m.prepareLocked(ctx, account)
}

// EnsureRunDir materializes the account's config dir when the source holds a
// login and the dir lacks .credentials.json (dir or file missing) or holds an
// older login than the source (a re-login). It reports whether it wrote
// anything. It creates nothing when the source has no credentials, never calls
// the token endpoint, and takes the account's lock; the caller must know that
// no job runs on the account (a running claude owns its config dir).
func (m *Materializer) EnsureRunDir(ctx context.Context, account string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := ValidAccount(account); err != nil {
		return false, err
	}
	if m.Source == nil {
		return false, errors.New("creds: no credential source")
	}
	defer m.lock(account)()
	if pend, err := m.flushLocked(ctx, account); pend {
		return false, err
	}
	src, err := m.Source.Load(ctx, account)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if _, ok := src[CredentialsFile]; !ok {
		return false, nil
	}
	if err := checkFiles(src); err != nil {
		return false, err
	}
	need, err := m.runNeeds(src, account)
	if err != nil || !need {
		return false, err
	}
	if _, err := m.prepareLocked(ctx, account); err != nil {
		return false, err
	}
	return true, nil
}

// runNeeds reports whether the run dir lacks the source's login or holds an
// older one. A missing root or dir counts as lacking.
func (m *Materializer) runNeeds(src Files, account string) (bool, error) {
	rr, err := m.openRunRoot(false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer rr.Close()
	ar, err := openChild(rr, m.runDir(), account, false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer ar.Close()
	rs, err := readRun(ar, m.ConfigDir(account))
	if err != nil {
		return false, err
	}
	if _, ok := rs.files[CredentialsFile]; !ok {
		return true, nil
	}
	_, write := plan(src, rs, true).toRun[CredentialsFile]
	return write, nil
}

// prepareLocked is Prepare with the account's lock held.
func (m *Materializer) prepareLocked(ctx context.Context, account string) (dir string, err error) {
	// A job must never start with a refresh token the server already replaced.
	if pend, err := m.flushLocked(ctx, account); pend {
		return "", err
	}

	rr, err := m.openRunRoot(true)
	if err != nil {
		return "", err
	}
	defer rr.Close()
	_, lerr := rr.Lstat(account)
	existed := lerr == nil
	// Runs after ar is closed (defers are LIFO): drop a dir this call made and
	// that is still empty. Remove refuses a non-empty dir.
	defer func() {
		if err != nil && !existed {
			_ = rr.Remove(account)
		}
	}()
	ar, err := openChild(rr, m.runDir(), account, true)
	if err != nil {
		return "", err
	}
	defer ar.Close()
	sweepTmp(ar)
	src, err := m.Source.Load(ctx, account)
	if err != nil {
		return "", err
	}
	if err := checkFiles(src); err != nil {
		return "", err
	}
	dir = m.ConfigDir(account)
	rs, err := readRun(ar, dir)
	if err != nil {
		return "", err
	}
	p := plan(src, rs, true)
	errs := p.errs
	for _, name := range allNames {
		if data, ok := p.toRun[name]; ok {
			if err := writeIn(ar, name, data); err != nil {
				errs = append(errs, fmt.Errorf("creds: write %s/%s: %w", account, name, unwrapPath(err)))
			}
		}
	}
	if len(p.toSrc) > 0 {
		if err := m.Source.Store(ctx, account, p.toSrc); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return "", errors.Join(errs...)
	}
	return dir, nil
}

// Sync copies changed run-dir files back to the source. It reports whether
// anything was stored. A run dir that does not exist is not an error. Run it
// for the last time only after the claude process has exited.
func (m *Materializer) Sync(ctx context.Context, account string) (bool, error) {
	if err := ValidAccount(account); err != nil {
		return false, err
	}
	defer m.lock(account)()
	out := m.syncLocked(ctx, account)
	return out.changed, out.err()
}

type syncOutcome struct {
	changed   bool
	credsSafe bool
	errs      []error
}

func (o syncOutcome) err() error { return errors.Join(o.errs...) }

func (m *Materializer) syncLocked(ctx context.Context, account string) syncOutcome {
	pend, ferr := m.flushLocked(ctx, account)
	out := m.syncLockedInner(ctx, account)
	if pend && ferr != nil {
		out.errs = append(out.errs, ferr)
		out.credsSafe = false
	}
	return out
}

func (m *Materializer) syncLockedInner(ctx context.Context, account string) syncOutcome {
	fail := func(err error) syncOutcome { return syncOutcome{errs: []error{err}} }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if m.Source == nil {
		return fail(errors.New("creds: no credential source"))
	}
	rr, err := m.openRunRoot(false)
	if errors.Is(err, fs.ErrNotExist) {
		return syncOutcome{credsSafe: true}
	}
	if err != nil {
		return fail(err)
	}
	defer rr.Close()
	ar, err := openChild(rr, m.runDir(), account, false)
	if errors.Is(err, fs.ErrNotExist) {
		return syncOutcome{credsSafe: true}
	}
	if err != nil {
		return fail(err)
	}
	defer ar.Close()
	rs, err := readRun(ar, m.ConfigDir(account))
	if err != nil {
		return fail(err)
	}
	src, err := m.Source.Load(ctx, account)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	p := plan(src, rs, false)
	out := syncOutcome{credsSafe: p.credsSafe, errs: p.errs}
	if len(p.toSrc) > 0 {
		if err := m.Source.Store(ctx, account, p.toSrc); err != nil {
			out.errs = append(out.errs, err)
		} else {
			out.changed = true
			out.credsSafe = out.credsSafe || p.credsPending
		}
	}
	return out
}

// Remove syncs the account's run dir back to the source and deletes it. It must
// run only after the claude process has exited. The dir is kept (and an error
// returned) while the run-dir credentials differ from the source and could not
// be stored. The one exception: a file the job made insecure (chmod, symlink,
// foreign owner) does not block the delete when the credentials are unreadable
// or equal to the source. Discard deletes without any of these checks.
func (m *Materializer) Remove(account string) error {
	if err := ValidAccount(account); err != nil {
		return err
	}
	defer m.lock(account)()
	out := m.syncLocked(context.Background(), account)
	if len(out.errs) > 0 {
		onlyInsecure := true
		for _, e := range out.errs {
			if !errors.Is(e, ErrInsecure) {
				onlyInsecure = false
			}
		}
		if !(out.credsSafe && onlyInsecure) {
			return out.err()
		}
	} else if !out.credsSafe {
		return errors.New("creds: run dir credentials are not stored")
	}
	return m.removeDir(account)
}

// Discard deletes the account's run dir without syncing. Use it only when the
// run dir is known to be worthless (for example after an ErrIdentity), and only
// after the claude process has exited.
func (m *Materializer) Discard(account string) error {
	if err := ValidAccount(account); err != nil {
		return err
	}
	defer m.lock(account)()
	return m.removeDir(account)
}

func (m *Materializer) removeDir(account string) error {
	rr, err := m.openRunRoot(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer rr.Close()
	return rr.RemoveAll(account) // does not follow a symlink at the top
}
