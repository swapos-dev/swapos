package job

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// notifyFloor is the id of the newest event that existed when the database first
// met the notifier.
const notifyFloor = `(SELECT value FROM meta WHERE key = 'notify_floor')`

// NotifyFloor returns the event id up to which child events never wake a job.
func (s *Store) NotifyFloor(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT `+notifyFloor).Scan(&n)
	return n, err
}

// WakeCandidates returns the done jobs that have a child event newer than both
// the notify floor and the "upto" of their last wake (or capped or suppressed
// wake) event.
func (s *Store) WakeCandidates(ctx context.Context) ([]string, error) {
	// CAST reads the digits after "upto=" and stops at the first other byte.
	rows, err := s.db.QueryContext(ctx, `SELECT j.id FROM jobs j WHERE j.state = ? AND EXISTS (
		SELECT 1 FROM events e WHERE e.job_id = j.id AND e.kind = ? AND e.id > MAX(`+notifyFloor+`,
			COALESCE((SELECT MAX(CAST(substr(w.detail, 6) AS INTEGER)) FROM events w
				WHERE w.job_id = j.id AND w.kind IN (?, ?, ?)), 0)))
		ORDER BY j.id`, string(Done), EvChild, EvWake, EvWakeCapped, EvWakeSuppressed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetStopActor records that actor (a job) is stopping jobID. It is written
// before the process is stopped, so that whoever records the job's end knows who
// caused it. It has a table of its own: saving a job row cannot overwrite it.
func (s *Store) SetStopActor(ctx context.Context, jobID, actor string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO stop_actors (job_id, actor) VALUES (?, ?)`, jobID, actor)
	return err
}

// StopActor returns the job recorded by SetStopActor, or "".
func (s *Store) StopActor(ctx context.Context, jobID string) (string, error) {
	var actor string
	err := s.db.QueryRowContext(ctx, `SELECT actor FROM stop_actors WHERE job_id = ?`, jobID).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return actor, err
}

// ClearStopActor forgets the record of one job.
func (s *Store) ClearStopActor(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stop_actors WHERE job_id = ?`, jobID)
	return err
}

// ClearUnfinishedStopActors forgets the records of jobs that are not finished:
// after a daemon restart no stop is in progress any more.
func (s *Store) ClearUnfinishedStopActors(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stop_actors WHERE job_id IN
		(SELECT id FROM jobs WHERE state NOT IN (?, ?, ?))`, string(Done), string(Failed), string(Cancelled))
	return err
}

// notifiable are the states of a root job that the user is told about.
var notifiable = []State{Done, Failed, Cancelled, Overrun, SuspendedLimit}

// Notifications returns the events of root jobs (no parent) that matter to the
// user: a move to done, failed (a max_runtime stop is one), cancelled, overrun or
// suspended_limit, and a capped wake. They are derived from the events table.
//
// With newest set it returns the last limit of them and ignores after; else the
// first limit with an id above after. Both are oldest first.
func (s *Store) Notifications(ctx context.Context, after int64, newest bool, limit int) ([]Event, error) {
	q := `SELECT e.id, e.job_id, e.at, e.kind, e.detail FROM events e JOIN jobs j ON j.id = e.job_id
		WHERE j.parent_id = '' AND e.id > ? AND (e.kind = ? OR (e.kind = ? AND (0`
	if newest {
		after = 0
	}
	a := []any{after, EvWakeCapped, EvState}
	for _, st := range notifiable {
		// instr finds the first arrow, which is Transition's own.
		q += ` OR substr(e.detail, instr(e.detail, '→ ') + 2) LIKE ? ESCAPE '!'`
		a = append(a, strings.ReplaceAll(string(st), "_", "!_")+": %")
	}
	q += `))) ORDER BY e.id`
	if newest {
		q += ` DESC`
	}
	q += ` LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, append(a, limit)...)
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
	if newest {
		slices.Reverse(out)
	}
	return out, rows.Err()
}
