package ledger

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// maxFileBytes bounds a ledger file read back from disk.
	maxFileBytes = 4 << 20
	// DefaultMaxFiles caps the ledger files in the directory (a full one is about
	// 300 KB, so this bounds the directory to about 1.5 GB).
	DefaultMaxFiles = 5000
	// maxHeld bounds the ledgers kept in memory; those beyond it are dropped and
	// load from disk again. What a dropped one had not saved (see TakeLost) is
	// rebuilt only as far as the transcript's tail still holds it.
	maxHeld = 256
	// maxReported bounds the memory of which jobs' persistence errors were reported.
	maxReported = 4096
	// reclaimEvery is how long a search for a finished job's file that found
	// none is not repeated: it lists the directory and asks about every file.
	reclaimEvery = time.Minute
	// staleTmp is the age after which Prune removes a leftover temp file.
	staleTmp = time.Minute
)

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Store keeps ledgers per job and persists each as <dir>/<job-id>.json
// (dir = <state_dir>/ledger: owned by the daemon, never job-writable).
// All methods are safe for concurrent use.
//
// Locking: the writes of a ledger (create, write, two fsyncs, rename) happen
// outside the store-wide lock, under a lock of that job only, so a slow write
// delays only that job. Some small I/O does happen under the store-wide lock:
// the one bounded read when Add first tracks a job, the unlink of a pruned or
// reclaimed file, and an Lstat after a write that failed or was skipped.
type Store struct {
	dir string
	// OnError, when set, hears about persistence errors (Flush from the probe has
	// no one to return them to), once per job until a write of it succeeds.
	OnError func(jobID string, err error)
	// MaxFiles caps the files in dir. At the cap the oldest ledger of a finished
	// job (see Finished) makes room; if there is none, the new job is not
	// persisted. 0 means DefaultMaxFiles.
	MaxFiles int
	// Finished reports that a job will not need its ledger to resume (it is in a
	// terminal state, or gone). Nil means no file is ever reclaimed at the cap.
	// It is called without any store lock held.
	Finished func(jobID string) bool

	beforeLock  func(jobID string)       // test hook: Flush, before it takes the job's write lock
	beforeWrite func(jobID string)       // test hook: runs under the job's write lock only
	writeFault  func(jobID string) error // test hook: makes a write fail
	beforeDrop  func(jobID string)       // test hook: Forget, between its Flush and the drop
	now         func() time.Time         // test hook: the clock of reclaimEvery

	mu       sync.Mutex
	jobs     map[string]*held
	disk     map[string]bool // ids that have (or are being given) a file in dir
	reported map[string]bool // ids whose persistence error OnError has heard
	lost     map[string]bool // ids evicted with something unsaved (see TakeLost)
	// noRoomUntil is set when reclaim found nothing; a removed file clears it.
	noRoomUntil time.Time
}

type held struct {
	l      *Ledger
	dirty  bool
	gen    uint64 // bumped on every change
	uses   uint64 // bumped on every Add, change or not
	flight int    // Flushes writing this entry; it is not dropped while > 0
	forget bool   // Forget arrived during a write: drop when the last one ends
	stuck  bool   // the last attempt to persist failed: eviction may drop it

	removed atomic.Bool // Remove was called: nothing may write the file any more
	wmu     sync.Mutex  // serializes writes of this job's file
	written uint64      // gen of the file's content (under wmu)
}

// NewStore creates dir (0700), checks it, removes leftover temp files and
// returns a store writing below it. The directory must be a real directory (no
// symlink) owned by the daemon's user or root; a looser mode is tightened
// through the opened handle.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ledger: create %s: %w", dir, err)
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("ledger: open %s (a symlink or not a directory?): %w", dir, err)
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("ledger: cannot read the directory owner")
	}
	if uid := int(st.Uid); uid != 0 && uid != os.Geteuid() {
		return nil, fmt.Errorf("ledger: %s is owned by uid %d, not root or the daemon", dir, uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := d.Chmod(0o700); err != nil {
			return nil, fmt.Errorf("ledger: tighten %s: %w", dir, err)
		}
	}
	s := &Store{dir: dir, jobs: map[string]*held{}, disk: map[string]bool{}, reported: map[string]bool{},
		lost: map[string]bool{}, now: time.Now}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("ledger: list %s: %w", dir, err)
	}
	for _, e := range ents {
		if isTemp(e.Name()) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		} else if id, ok := fileID(e.Name()); ok {
			s.disk[id] = true
		}
	}
	return s, nil
}

// Dir returns the directory the ledgers are written to.
func (s *Store) Dir() string { return s.dir }

func (s *Store) maxFiles() int {
	if s.MaxFiles > 0 {
		return s.MaxFiles
	}
	return DefaultMaxFiles
}

func validID(id string) bool { return idRe.MatchString(id) && !strings.Contains(id, "..") }

func isTemp(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, ".json.tmp-")
}

// fileID returns the job id of a ledger file name.
func fileID(name string) (string, bool) {
	id, ok := strings.CutSuffix(name, ".json")
	return id, ok && validID(id)
}

func (s *Store) path(jobID string) string { return filepath.Join(s.dir, jobID+".json") }

// unlinkUntracked removes the file of a job the store does not hold. Check and
// unlink happen under s.mu: a Flush needs a held entry, so none can slip between.
//
// What the caller decided before (Prune's keep, reclaim's Finished) is not
// covered: it comes from the job store, which s.mu does not lock. A job retried
// between that answer and the unlink loses its ledger file. This is left so: the
// window is the moment between two statements, it takes a retry of a job that is
// past retention (or the oldest finished one at the file cap), and the cost is a
// resume with the generic prompt. Closing it would tie this package to the
// supervisor's job locks.
func (s *Store) unlinkUntracked(jobID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[jobID] != nil {
		return false
	}
	if err := os.Remove(s.path(jobID)); err != nil {
		return false
	}
	delete(s.disk, jobID)
	delete(s.reported, jobID)
	s.noRoomUntil = time.Time{}
	return true
}

// Prune removes temp files left by a crash and the ledger files of jobs for which
// keep returns false (given the file's modification time); ledgers held in memory
// stay. Call it at start and now and then. It returns the number of files removed.
func (s *Store) Prune(keep func(id string, modTime time.Time) bool) int {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if isTemp(e.Name()) {
			if time.Since(fi.ModTime()) > staleTmp && os.Remove(filepath.Join(s.dir, e.Name())) == nil {
				removed++
			}
			continue
		}
		if id, ok := fileID(e.Name()); ok && keep != nil && !keep(id, fi.ModTime()) && s.unlinkUntracked(id) {
			removed++
		}
	}
	return removed
}

// reclaim removes the oldest ledger file of a finished job that is not held, and
// reports whether it removed one.
func (s *Store) reclaim() bool {
	if s.Finished == nil {
		return false
	}
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return false
	}
	type file struct {
		id  string
		mod time.Time
	}
	var files []file
	for _, e := range ents {
		if id, ok := fileID(e.Name()); ok {
			if fi, err := e.Info(); err == nil {
				files = append(files, file{id, fi.ModTime()})
			}
		}
	}
	sort.Slice(files, func(i, k int) bool { return files[i].mod.Before(files[k].mod) })
	for _, f := range files {
		if s.Finished(f.id) && s.unlinkUntracked(f.id) {
			return true
		}
	}
	return false
}

// Remove drops a job's ledger from memory and disk (job retention). A Flush
// already under way cannot bring the file back.
func (s *Store) Remove(jobID string) error {
	if !validID(jobID) {
		return fmt.Errorf("ledger: invalid job id %q", jobID)
	}
	s.mu.Lock()
	h := s.jobs[jobID]
	delete(s.jobs, jobID)
	if h != nil {
		h.removed.Store(true)
	}
	s.mu.Unlock()
	if h != nil {
		h.wmu.Lock() // wait for a write that passed the check before the flag was set
		defer h.wmu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.path(jobID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.disk, jobID)
	delete(s.reported, jobID)
	delete(s.lost, jobID)
	s.noRoomUntil = time.Time{}
	return nil
}

// Held returns the ids of the jobs whose ledger is in memory.
func (s *Store) Held() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.jobs))
	for id := range s.jobs {
		ids = append(ids, id)
	}
	return ids
}

// track returns the held ledger of a job, loading it from disk the first time;
// it is the entry the probe's Add and Flush work on. The caller holds s.mu (the
// load is one bounded file read).
func (s *Store) track(jobID string) (*held, error) {
	if !validID(jobID) {
		return nil, fmt.Errorf("ledger: invalid job id %q", jobID)
	}
	if h := s.jobs[jobID]; h != nil {
		return h, nil
	}
	if len(s.jobs) >= maxHeld {
		s.evict()
	}
	l, err := s.load(jobID)
	if err != nil {
		l = New(jobID) // an unreadable file starts over; the transcript tail rebuilds most of it
	}
	h := &held{l: l}
	s.jobs[jobID] = h
	return h, err
}

// evict makes room, down to half of maxHeld at most: first ledgers that are saved
// and have no call in flight, then those that cannot be persisted (they would be
// pinned for ever), then saved ones with calls in flight. An entry being written
// is never dropped. The caller holds s.mu.
func (s *Store) evict() {
	passes := []func(*held) bool{
		func(h *held) bool { return !h.dirty && len(h.l.pending) == 0 },
		func(h *held) bool { return h.stuck },
		func(h *held) bool { return !h.dirty },
	}
	for _, droppable := range passes {
		for id, h := range s.jobs {
			if len(s.jobs) < maxHeld/2 {
				return
			}
			if h.flight == 0 && droppable(h) {
				// Open calls are never saved, so a clean entry can lose them too.
				if h.dirty || len(h.l.pending) > 0 {
					if len(s.lost) >= maxReported {
						clear(s.lost)
					}
					s.lost[id] = true
				}
				delete(s.jobs, id)
			}
		}
		if len(s.jobs) < maxHeld {
			return
		}
	}
}

// TakeLost reports, once, that the job's ledger was evicted with something that
// is not in its file. Whoever feeds Add has moved past those lines: it has to
// read the transcript's tail again.
func (s *Store) TakeLost(jobID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lost := s.lost[jobID]
	delete(s.lost, jobID)
	return lost
}

func (s *Store) load(jobID string) (*Ledger, error) {
	f, err := os.OpenFile(s.path(jobID), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return New(jobID), nil
		}
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("ledger: %s is not a regular file", f.Name())
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileBytes {
		return nil, errors.New("ledger: file too large")
	}
	l := new(Ledger)
	if err := json.Unmarshal(b, l); err != nil {
		return nil, err
	}
	l.Sanitize()
	l.JobID = jobID
	return l, nil
}

// report tells OnError about a job's persistence error, once until it recovers.
func (s *Store) report(jobID string, err error) {
	s.mu.Lock()
	seen := s.reported[jobID]
	if !seen {
		if len(s.reported) >= maxReported {
			clear(s.reported)
		}
		s.reported[jobID] = true
	}
	s.mu.Unlock()
	if !seen && s.OnError != nil {
		s.OnError(jobID, err)
	}
}

// Add folds one transcript line of the job into its ledger (see Ledger.Add).
// The change is kept in memory until Flush.
func (s *Store) Add(jobID string, line []byte, main bool) {
	s.mu.Lock()
	h, err := s.track(jobID)
	if h != nil {
		h.forget = false
		h.uses++
		if h.l.Add(line, main) {
			h.dirty = true
			h.gen++
		}
	}
	s.mu.Unlock()
	if h != nil && err != nil {
		s.report(jobID, err)
	}
}

// Flush writes the job's ledger if it changed since the last Flush. The ledger is
// serialized under the store lock; it is written outside it, under a lock of this
// job only.
func (s *Store) Flush(jobID string) error {
	var (
		h   *held
		b   []byte
		gen uint64
	)
	for attempt := 0; ; attempt++ {
		s.mu.Lock()
		h = s.jobs[jobID]
		if h == nil || !h.dirty {
			s.mu.Unlock()
			return nil
		}
		if !s.disk[jobID] && len(s.disk) >= s.maxFiles() {
			if attempt == 0 && !s.now().Before(s.noRoomUntil) {
				s.mu.Unlock()
				if s.reclaim() {
					continue
				}
				s.mu.Lock()
				s.noRoomUntil = s.now().Add(reclaimEvery)
			}
			h.stuck = true
			n := len(s.disk)
			s.mu.Unlock()
			err := fmt.Errorf("ledger: %d files in %s and none of a finished job, not persisting job %s", n, s.dir, jobID)
			s.report(jobID, err)
			return err
		}
		var err error
		if b, err = json.Marshal(h.l); err != nil {
			s.mu.Unlock()
			return err
		}
		gen = h.gen
		s.disk[jobID] = true // reserve the slot
		h.dirty = false
		h.flight++
		s.mu.Unlock()
		break
	}

	if s.beforeLock != nil {
		s.beforeLock(jobID)
	}
	h.wmu.Lock()
	if s.beforeWrite != nil {
		s.beforeWrite(jobID)
	}
	var err error
	wrote := false
	// A newer Flush of this job may have won the race for wmu; Remove forbids writing.
	if !h.removed.Load() && gen > h.written {
		if s.writeFault != nil {
			err = s.writeFault(jobID)
		}
		if err == nil {
			err = s.write(jobID, b)
		}
		if err == nil {
			h.written, wrote = gen, true
		}
	}
	h.wmu.Unlock()

	s.mu.Lock()
	h.flight--
	switch {
	case err != nil:
		h.dirty, h.stuck = true, true // the next Flush retries
	case wrote:
		h.stuck = false
		delete(s.reported, jobID)
	}
	switch cur := s.jobs[jobID]; {
	case h.removed.Load(): // Remove takes the file and its count away itself
	case wrote:
		// Again: an overlapping Flush that failed may have given the slot back
		// before this file was there.
		s.disk[jobID] = true
	case cur == nil || cur.flight == 0:
		// Give the reserved slot back unless a file is there. While another Flush
		// of the job is under way, the slot is its to settle.
		if _, serr := os.Lstat(s.path(jobID)); errors.Is(serr, os.ErrNotExist) {
			delete(s.disk, jobID)
		}
	}
	if h.forget && h.flight == 0 && s.jobs[jobID] == h {
		delete(s.jobs, jobID)
	}
	s.mu.Unlock()
	if err != nil {
		s.report(jobID, err)
	}
	return err
}

// Get returns a copy of the job's ledger; an empty one when the job has none. A
// job the probe is not following is read from its file and not cached.
func (s *Store) Get(jobID string) *Ledger {
	if !validID(jobID) {
		return nil
	}
	s.mu.Lock()
	if h := s.jobs[jobID]; h != nil {
		c := h.l.Clone()
		s.mu.Unlock()
		return c
	}
	s.mu.Unlock()
	l, err := s.load(jobID)
	if err != nil {
		return New(jobID)
	}
	return l
}

// Forget saves the job's ledger and drops it from memory (the file stays). While
// another Flush is writing it, it is dropped when that write ends. An Add that
// arrives meanwhile (the job was retried and is followed again) keeps it: its
// lines would be in no file. A ledger that cannot be written is dropped too; a
// caller that dropped its read position with it reads the transcript's tail
// again, which rebuilds the recent part.
func (s *Store) Forget(jobID string) {
	s.mu.Lock()
	before := s.jobs[jobID]
	var uses uint64
	if before != nil {
		uses = before.uses
	}
	s.mu.Unlock()
	if before == nil {
		return
	}
	_ = s.Flush(jobID)
	if s.beforeDrop != nil {
		s.beforeDrop(jobID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.jobs[jobID]
	switch {
	case h != before || h.uses != uses:
	case h.flight > 0:
		h.forget = true
	default:
		delete(s.jobs, jobID)
	}
}

// write replaces <dir>/<id>.json atomically: a temp file in the same directory,
// fsync, rename, fsync of the directory. A reader sees the old or the new file.
func (s *Store) write(jobID string, b []byte) error {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	final := s.path(jobID)
	tmp := filepath.Join(s.dir, "."+jobID+".json.tmp-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(s.dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
