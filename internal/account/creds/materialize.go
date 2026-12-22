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
	"sync/atomic"
	"syscall"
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
	// OrphanUID, when set (>= 0), is the job uid whose ownership of a run copy that
	// no job of this process holds is accepted by Prepare, EnsureRunDir and
	// ReadConfigFile (SWAPOS-75). Such a copy is what an earlier daemon left while
	// its job's cgroup was still populated: Reconcile restarts that job, and the
	// pick that precedes the restart prepares the account. Everything in the copy
	// is still checked as untrusted input (type, mode, links, size, content); only
	// the owner rule widens, and only for a copy that is in fact owned by that uid.
	OrphanUID *int

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// pend holds refreshed credentials that could not be stored (see
	// RefreshIfNeeded); guarded by mu, used under the account's lock.
	pend map[string]*pendingCreds
	// acq tracks run copies handed to a job (Acquire); guarded by mu.
	acq map[string]*acqState
	// insecure holds the last ErrInsecure per account that blocked a Remove or
	// Sync; guarded by mu. insecureN counts every such event.
	insecure  map[string]error
	insecureN atomic.Uint64

	// fsCheck replaces onTmpfs in tests.
	fsCheck func(string) (bool, error)
}

// acqState is one account's run copy while jobs use it (ADR-0014). uid stays set
// after the last release until the run copy is gone, so a copy that could not be
// removed is still read with the right owner rule.
type acqState struct {
	refs int
	uid  int
}

func (m *Materializer) runDir() string {
	if m.RunDir == "" {
		return DefaultRunDir
	}
	return filepath.Clean(m.RunDir)
}

// AccountDir returns <RunDir>/<account>: the directory a job owns while it runs
// (it holds Claude Code's sibling lock dir "config.lock" next to config/).
func (m *Materializer) AccountDir(account string) string {
	return filepath.Join(m.runDir(), account)
}

// ConfigDir returns <RunDir>/<account>/config, the account's CLAUDE_CONFIG_DIR;
// it matches claude.AccountPicker.ConfigDir.
func (m *Materializer) ConfigDir(account string) string {
	return filepath.Join(m.AccountDir(account), configName)
}

// configName is the CLAUDE_CONFIG_DIR directory inside <RunDir>/<account>.
const configName = "config"

// jobUIDOf returns the job uid whose files count as ours for the account, or
// noJob.
func (m *Materializer) jobUIDOf(account string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.acq[account]; st != nil {
		return st.uid
	}
	return noJob
}

// ownerRule returns the job uid whose files count as ours for the account: the one
// of the copy a job holds, else OrphanUID when the account's run directory is in
// fact owned by that uid (a leftover of an earlier daemon), else noJob. rr is the
// run root; the directory is looked at with Lstat, never followed.
func (m *Materializer) ownerRule(rr *os.Root, account string) int {
	if job := m.jobUIDOf(account); job != noJob {
		return job
	}
	if m.OrphanUID == nil || *m.OrphanUID < 0 || *m.OrphanUID == euid() {
		return noJob
	}
	fi, err := rr.Lstat(account)
	if err != nil || !fi.IsDir() {
		return noJob // missing, a link or a file: the normal checks report it
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == *m.OrphanUID {
		return *m.OrphanUID
	}
	return noJob
}

func (m *Materializer) inUse(account string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.acq[account]
	return st != nil && st.refs > 0
}

// InsecureCount is how many times a run copy was found with an unexpected owner,
// mode, symlink or file type (ErrInsecure). The daemon logs an alert when it grows.
func (m *Materializer) InsecureCount() uint64 { return m.insecureN.Load() }

// Insecure returns, per account, the ErrInsecure that currently blocks removing
// its run copy. An entry goes away when the copy is removed or discarded.
func (m *Materializer) Insecure() map[string]error {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]error, len(m.insecure))
	for k, v := range m.insecure {
		out[k] = v
	}
	return out
}

func (m *Materializer) noteInsecure(account string, errs []error) {
	for _, e := range errs {
		if errors.Is(e, ErrInsecure) {
			m.insecureN.Add(1)
			m.mu.Lock()
			if m.insecure == nil {
				m.insecure = map[string]error{}
			}
			m.insecure[account] = e
			m.mu.Unlock()
			return
		}
	}
}

// openAccount opens <RunDir>/<account> (acct) and its config/ (cfg) below the
// run root rr. Both are checked: real directories, owned by the daemon or job,
// mode 0700. A missing one wraps fs.ErrNotExist (with create they are made).
func (m *Materializer) openAccount(rr *os.Root, account string, create bool, job int) (acct, cfg *os.Root, err error) {
	acct, err = openChildOpt(rr, m.runDir(), account, create, job)
	if err != nil {
		return nil, nil, err
	}
	cfg, err = openChildOpt(acct, m.AccountDir(account), configName, create, job)
	if err != nil {
		_ = acct.Close()
		return nil, nil, err
	}
	return acct, cfg, nil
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
	// 0711: a job reaches its own <account>/ through the run dir (ADR-0014).
	r, err := openBaseOpt(rd, create, noJob, 0o711)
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
func readRun(ar *os.Root, display string, job int) (runState, error) {
	rs := runState{files: Files{}, insecure: map[string]error{}, bad: map[string]error{}}
	for _, name := range allNames {
		b, err := readInJob(ar, display, name, job)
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
			if name == CredentialsFile && shas {
				// A job wrote this file: it enters the source only as a refresh of the
				// stored login (identity from the source, never from the run copy).
				if err := checkRefresh(s, cur, nowFn()); err != nil {
					r.errs = append(r.errs, err)
					continue
				}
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
		// An insecure credentials file (foreign owner, symlink, bad mode) is never
		// safe to delete: a token the job refreshed in it would be lost, and with
		// it the login (ADR-0013, ADR-0014 §2). The error blocks Remove.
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
	if m.inUse(account) {
		return false, nil // a job owns the run copy
	}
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
	job := m.ownerRule(rr, account)
	ac, ar, err := m.openAccount(rr, account, false, job)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer ac.Close()
	defer ar.Close()
	rs, err := readRun(ar, m.ConfigDir(account), job)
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
	// Runs after the roots are closed (defers are LIFO): drop dirs this call made
	// and that are still empty. Remove refuses a non-empty dir.
	defer func() {
		if err != nil && !existed {
			_ = rr.Remove(filepath.Join(account, configName))
			_ = rr.Remove(account)
		}
	}()
	job := m.ownerRule(rr, account)
	ac, ar, err := m.openAccount(rr, account, true, job)
	if err != nil {
		return "", err
	}
	defer ac.Close()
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
	rs, err := readRun(ar, dir, job)
	if err != nil {
		return "", err
	}
	p := plan(src, rs, true)
	errs := p.errs
	for _, name := range allNames {
		if data, ok := p.toRun[name]; ok {
			if err := writeInOwner(ar, name, data, job); err != nil {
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
		m.noteInsecure(account, errs)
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
	m.noteInsecure(account, out.errs)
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
	job := m.jobUIDOf(account)
	ac, ar, err := m.openAccount(rr, account, false, job)
	if errors.Is(err, fs.ErrNotExist) {
		return syncOutcome{credsSafe: true}
	}
	if err != nil {
		if errors.Is(err, ErrInsecure) {
			// the dir itself was tampered with: report it and keep it
			return syncOutcome{errs: []error{err}}
		}
		return fail(err)
	}
	defer ac.Close()
	defer ar.Close()
	rs, err := readRun(ar, m.ConfigDir(account), job)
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
	if m.inUse(account) {
		return ErrInUse
	}
	return m.removeLocked(account)
}

// removeLocked is Remove with the account's lock held and no job using the copy.
// Any error from the sync blocks the delete, an ErrInsecure above all: a file the
// job made insecure (symlink, foreign owner, bad mode, wrong type) might hold a
// refreshed token, so it is never treated as safe to delete. It is counted and
// reported through InsecureCount/Insecure.
func (m *Materializer) removeLocked(account string) error {
	out := m.syncLocked(context.Background(), account)
	if len(out.errs) > 0 {
		return out.err()
	}
	if !out.credsSafe {
		return errors.New("creds: run dir credentials are not stored")
	}
	return m.removeDir(account)
}

// Discard deletes the account's run dir without syncing. Use it only when the
// run dir is known to be worthless (for example after an ErrIdentity or an
// ErrInsecure the operator has looked at), and only after the claude process has
// exited. It refuses while a job holds the run copy.
func (m *Materializer) Discard(account string) error {
	if err := ValidAccount(account); err != nil {
		return err
	}
	defer m.lock(account)()
	if m.inUse(account) {
		return ErrInUse
	}
	return m.removeDir(account)
}

// removeDir deletes <RunDir>/<account> and forgets its job owner and alerts.
func (m *Materializer) removeDir(account string) error {
	rr, err := m.openRunRoot(false)
	if errors.Is(err, fs.ErrNotExist) {
		m.forget(account)
		return nil
	}
	if err != nil {
		return err
	}
	defer rr.Close()
	if err := rr.RemoveAll(account); err != nil { // does not follow a symlink at the top
		return err
	}
	m.forget(account)
	return nil
}

func (m *Materializer) forget(account string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.acq, account)
	delete(m.insecure, account)
}

// Acquire hands the account's run copy to a job (ADR-0014 §2) and returns the
// CLAUDE_CONFIG_DIR (<RunDir>/<account>/config).
//
// The first Acquire of an account materializes the run copy (like Prepare) and,
// when jobUID >= 0, gives <RunDir>/<account>/ and everything in it to jobUID
// (directories 0700, files 0600) through os.Root and open descriptors, never by
// path. Concurrent jobs of one account share the copy (reference count): every
// Acquire after the first returns the same directory, and all of them must pass
// the same jobUID. While the account is acquired, credential files owned by the
// daemon euid or jobUID are accepted; any other owner, symlinks, non-regular
// files and wrong modes are ErrInsecure.
//
// release is for the job's end, after the job's cgroup is empty (no Claude Code
// process left). It is safe to call more than once. The last release syncs the
// credentials back to the source and deletes the run copy (no symlink followed).
// If the sync fails, in particular with ErrInsecure, the run copy is kept and the
// error is returned; InsecureCount and Insecure report it for the daemon's alert.
//
// jobUID -1 keeps today's behaviour: nothing is chowned, the daemon uid owns the
// copy.
func (m *Materializer) Acquire(ctx context.Context, account string, jobUID int) (configDir string, release func() error, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if err := ValidAccount(account); err != nil {
		return "", nil, err
	}
	if m.Source == nil {
		return "", nil, errors.New("creds: no credential source")
	}
	if jobUID < -1 {
		return "", nil, fmt.Errorf("creds: invalid job uid %d", jobUID)
	}
	defer m.lock(account)()

	m.mu.Lock()
	if m.acq == nil {
		m.acq = map[string]*acqState{}
	}
	st := m.acq[account]
	if st != nil && st.refs > 0 {
		if st.uid != jobUID {
			m.mu.Unlock()
			return "", nil, fmt.Errorf("creds: account %s is held by job uid %d, not %d", account, st.uid, jobUID)
		}
		st.refs++
		m.mu.Unlock()
		return m.ConfigDir(account), m.releaseFn(account), nil
	}
	prev := st
	m.acq[account] = &acqState{uid: jobUID} // the owner rule applies from here on
	m.mu.Unlock()

	dir, err := m.firstAcquire(ctx, account, jobUID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if prev != nil {
			m.acq[account] = prev
		} else {
			delete(m.acq, account)
		}
		return "", nil, err
	}
	m.acq[account].refs = 1
	return dir, m.releaseFn(account), nil
}

func (m *Materializer) firstAcquire(ctx context.Context, account string, jobUID int) (string, error) {
	dir, err := m.prepareLocked(ctx, account)
	if err != nil {
		return "", err
	}
	if jobUID < 0 {
		return dir, nil
	}
	rr, err := m.openRunRoot(false)
	if err != nil {
		return "", err
	}
	defer rr.Close()
	// The run root stays ours (openRunRoot checked the owner); only its mode
	// opens to 0711 so the job can reach its own <account>/.
	d, err := rr.Open(".")
	if err != nil {
		return "", err
	}
	err = d.Chmod(0o711)
	_ = d.Close()
	if err != nil {
		return "", err
	}
	ac, err := openChildOpt(rr, m.runDir(), account, false, jobUID)
	if err != nil {
		return "", err
	}
	defer ac.Close()
	if err := handOver(ac, m.AccountDir(account), jobUID, -1); err != nil {
		return "", err
	}
	return dir, nil
}

// releaseFn returns the once-only release of one Acquire.
func (m *Materializer) releaseFn(account string) func() error {
	var once sync.Once
	var rerr error
	return func() error {
		once.Do(func() { rerr = m.release(account) })
		return rerr
	}
}

func (m *Materializer) release(account string) error {
	defer m.lock(account)()
	m.mu.Lock()
	st := m.acq[account]
	if st == nil || st.refs == 0 {
		m.mu.Unlock()
		return nil
	}
	st.refs--
	last := st.refs == 0
	m.mu.Unlock()
	if !last {
		return nil
	}
	return m.removeLocked(account)
}
