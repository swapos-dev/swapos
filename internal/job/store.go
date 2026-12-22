package job

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, keeps CGO_ENABLED=0 builds working
)

// ErrNotFound is returned when a job id does not exist.
var ErrNotFound = errors.New("job not found")

// Store persists jobs and their events in SQLite so that jobs and timers survive
// a daemon restart or a reboot (ADR-0006 §1).
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id                TEXT PRIMARY KEY,
	parent_id         TEXT NOT NULL DEFAULT '',
	project           TEXT NOT NULL DEFAULT '',
	session           TEXT NOT NULL DEFAULT '',
	account           TEXT NOT NULL DEFAULT '',
	state             TEXT NOT NULL,
	reason            TEXT NOT NULL DEFAULT '',
	created_at        INTEGER NOT NULL,
	started_at        INTEGER NOT NULL DEFAULT 0,
	finished_at       INTEGER NOT NULL DEFAULT 0,
	last_progress     INTEGER NOT NULL DEFAULT 0,
	expected_ns       INTEGER NOT NULL DEFAULT 0,
	max_runtime_ns    INTEGER NOT NULL DEFAULT 0,
	stall_after_ns    INTEGER NOT NULL DEFAULT 0,
	restarts          INTEGER NOT NULL DEFAULT 0,
	nudges            INTEGER NOT NULL DEFAULT 0,
	nudged_at         INTEGER NOT NULL DEFAULT 0,
	reset_at          INTEGER NOT NULL DEFAULT 0,
	probed_at         INTEGER NOT NULL DEFAULT 0,
	expected_notified INTEGER NOT NULL DEFAULT 0,
	reconcile_restarts INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS jobs_state ON jobs(state);
CREATE INDEX IF NOT EXISTS jobs_parent ON jobs(parent_id);
CREATE TABLE IF NOT EXISTS events (
	id     INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id TEXT NOT NULL,
	at     INTEGER NOT NULL,
	kind   TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_job ON events(job_id, id);
-- A job stopping another one, recorded before the stop (see SetStopActor).
CREATE TABLE IF NOT EXISTS stop_actors (
	job_id TEXT PRIMARY KEY,
	actor  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value INTEGER NOT NULL
);
-- Written once, when a database first meets the notifier: events recorded before
-- that never wake a job (an upgrade must not wake every old parent).
INSERT OR IGNORE INTO meta (key, value) SELECT 'notify_floor', COALESCE(MAX(id), 0) FROM events;
CREATE TABLE IF NOT EXISTS specs (
	job_id TEXT PRIMARY KEY REFERENCES jobs(id),
	spec   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workdirs (
	job_id TEXT PRIMARY KEY REFERENCES jobs(id),
	path   TEXT NOT NULL,
	dev    INTEGER NOT NULL,
	ino    INTEGER NOT NULL
);
`

// Open opens (and creates if needed) the store at path.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; avoids SQLITE_BUSY between our own connections
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := addMissingColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// addedColumns are jobs columns that older databases do not have. Each is added
// with ALTER TABLE when missing, so opening is idempotent.
var addedColumns = []struct{ name, def string }{
	{"reconcile_restarts", "INTEGER NOT NULL DEFAULT 0"},
}

func addMissingColumns(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('jobs')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		have[n] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, c := range addedColumns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE jobs ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func ns(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func tm(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

const cols = `id, parent_id, project, session, account, state, reason, created_at, started_at,
	finished_at, last_progress, expected_ns, max_runtime_ns, stall_after_ns, restarts, nudges,
	nudged_at, reset_at, probed_at, expected_notified, reconcile_restarts`

func args(j *Job) []any {
	return []any{j.ID, j.ParentID, j.Project, j.Session, j.Account, string(j.State), j.Reason,
		ns(j.CreatedAt), ns(j.StartedAt), ns(j.FinishedAt), ns(j.LastProgress),
		int64(j.ExpectedDuration), int64(j.MaxRuntime), int64(j.StallAfter),
		j.Restarts, j.Nudges, ns(j.NudgedAt), ns(j.ResetAt), ns(j.ProbedAt), b2i(j.ExpectedNotified), j.ReconcileRestarts}
}

// Save inserts or replaces j and appends events, atomically.
func (s *Store) Save(ctx context.Context, j *Job, events ...Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveTx(ctx, tx, j, events); err != nil {
		return err
	}
	return tx.Commit()
}

func saveTx(ctx context.Context, tx *sql.Tx, j *Job, events []Event) error {
	ph := strings.TrimSuffix(strings.Repeat("?,", 21), ",")
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO jobs (`+cols+`) VALUES (`+ph+`)`, args(j)...); err != nil {
		return err
	}
	for _, e := range events {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (job_id, at, kind, detail) VALUES (?,?,?,?)`,
			e.JobID, ns(e.At), e.Kind, e.Detail); err != nil {
			return err
		}
	}
	return nil
}

// AddEvents appends events without changing any job.
func (s *Store) AddEvents(ctx context.Context, events ...Event) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range events {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (job_id, at, kind, detail) VALUES (?,?,?,?)`,
			e.JobID, ns(e.At), e.Kind, e.Detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type scanner interface{ Scan(...any) error }

func scanJob(r scanner) (*Job, error) {
	var j Job
	var state string
	var created, started, finished, progress, nudged, reset, probed int64
	var expected, maxRun, stall int64
	var notified int
	err := r.Scan(&j.ID, &j.ParentID, &j.Project, &j.Session, &j.Account, &state, &j.Reason,
		&created, &started, &finished, &progress, &expected, &maxRun, &stall,
		&j.Restarts, &j.Nudges, &nudged, &reset, &probed, &notified, &j.ReconcileRestarts)
	if err != nil {
		return nil, err
	}
	j.State = State(state)
	j.CreatedAt, j.StartedAt, j.FinishedAt, j.LastProgress = tm(created), tm(started), tm(finished), tm(progress)
	j.NudgedAt, j.ResetAt, j.ProbedAt = tm(nudged), tm(reset), tm(probed)
	j.ExpectedDuration, j.MaxRuntime, j.StallAfter = time.Duration(expected), time.Duration(maxRun), time.Duration(stall)
	j.ExpectedNotified = notified != 0
	return &j, nil
}

// Get returns the job with the given id.
func (s *Store) Get(ctx context.Context, id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

// List returns jobs in any of the given states (all jobs if none), oldest first.
func (s *Store) List(ctx context.Context, states ...State) ([]*Job, error) {
	q := `SELECT ` + cols + ` FROM jobs`
	var a []any
	if len(states) > 0 {
		q += ` WHERE state IN (` + strings.TrimSuffix(strings.Repeat("?,", len(states)), ",") + `)`
		for _, st := range states {
			a = append(a, string(st))
		}
	}
	q += ` ORDER BY created_at, id`
	return s.query(ctx, q, a...)
}

// Children returns the direct children of a job.
func (s *Store) Children(ctx context.Context, parentID string) ([]*Job, error) {
	return s.query(ctx, `SELECT `+cols+` FROM jobs WHERE parent_id = ? ORDER BY created_at, id`, parentID)
}

func (s *Store) query(ctx context.Context, q string, a ...any) ([]*Job, error) {
	rows, err := s.db.QueryContext(ctx, q, a...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// LastLaunchEvent returns the newest event of a job that says how its launches
// stand: EvLaunchFailed, EvLaunchOK, or a transition to queued (a new run). See
// LastRunEvent.
func (s *Store) LastLaunchEvent(ctx context.Context, jobID string) (Event, bool, error) {
	return s.LastRunEvent(ctx, jobID, EvLaunchFailed, EvLaunchOK)
}

// LastRunEvent returns the newest event of a job that is of one of the kinds, or
// is a transition to queued (a new run, which ends whatever the kinds counted).
// It reads from the end of the timeline and returns at the first such event;
// child events and other kinds are not loaded. Without one (a job that has none
// of the kinds and was never queued again) the index is walked over the whole
// timeline.
func (s *Store) LastRunEvent(ctx context.Context, jobID string, kinds ...string) (Event, bool, error) {
	var found Event
	ok := false
	err := s.scanBack(ctx, jobID, append(kinds, EvState), func(e Event) bool {
		// A state event is judged by its parsed target: a reason may quote anything.
		if to, parsed := TransitionTarget(e.Detail); e.Kind != EvState || (parsed && to == Queued) {
			found, ok = e, true
			return false
		}
		return true
	})
	return found, ok, err
}

// LastEventOf returns the newest event of a job that is of one of the kinds.
func (s *Store) LastEventOf(ctx context.Context, jobID string, kinds ...string) (Event, bool, error) {
	var found Event
	ok := false
	err := s.scanBack(ctx, jobID, kinds, func(e Event) bool {
		found, ok = e, true
		return false
	})
	return found, ok, err
}

// RunStateEvents returns the state events of a job since it was last queued
// (that transition excluded), oldest first.
func (s *Store) RunStateEvents(ctx context.Context, jobID string) ([]Event, error) {
	var out []Event
	err := s.scanBack(ctx, jobID, []string{EvState}, func(e Event) bool {
		if to, ok := TransitionTarget(e.Detail); ok && to == Queued {
			return false
		}
		out = append(out, e)
		return true
	})
	slices.Reverse(out)
	return out, err
}

// scanBack calls fn on the job's events of the given kinds, newest first, until
// it returns false. fn must not use the store: the connection is busy.
func (s *Store) scanBack(ctx context.Context, jobID string, kinds []string, fn func(Event) bool) error {
	a := []any{jobID}
	for _, k := range kinds {
		a = append(a, k)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, job_id, at, kind, detail FROM events
		WHERE job_id = ? AND kind IN (`+strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")+`) ORDER BY id DESC`, a...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&e.ID, &e.JobID, &at, &e.Kind, &e.Detail); err != nil {
			return err
		}
		e.At = tm(at)
		if !fn(e) {
			return nil
		}
	}
	return rows.Err()
}

// Events returns a job's timeline, oldest first.
func (s *Store) Events(ctx context.Context, jobID string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, job_id, at, kind, detail FROM events WHERE job_id = ? ORDER BY id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&e.ID, &e.JobID, &at, &e.Kind, &e.Detail); err != nil {
			return nil, err
		}
		e.At = tm(at)
		out = append(out, e)
	}
	return out, rows.Err()
}
