// Package outstore is the tool-output sandbox (ARCHITECTURE.md §7): large tool
// output is stored in full in SQLite and indexed with FTS5, so that the model can
// be given a compacted version plus a handle from which it can read exact lines or
// search the original. Nothing is lost; compaction always has a retrieval path.
//
// The database can contain secrets that a command printed. It lives in the user's
// state directory with mode 0600 (directory 0700) and is never synced anywhere.
package outstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, keeps CGO_ENABLED=0 builds working
)

// Defaults for retention; override with SWAPOS_OUT_MAX_BYTES / SWAPOS_OUT_MAX_AGE.
const (
	DefaultMaxBytes int64 = 512 << 20
	DefaultMaxAge         = 7 * 24 * time.Hour
	chunkLines            = 40
)

// ErrNotFound is returned when a handle does not exist.
var ErrNotFound = errors.New("output handle not found")

// Record is one stored tool output stream.
type Record struct {
	Handle    string
	CreatedAt time.Time // zero on Put means now
	SessionID string
	ToolUseID string
	ToolName  string
	Command   string
	Stream    string // "stdout", "stderr" or "output"
	Bytes     int
	Lines     int
	Body      string
}

// Hit is one search result: a chunk of lines that matched.
type Hit struct {
	Handle    string
	FirstLine int // 1-based, inclusive
	LastLine  int
	Snippet   string
}

// Store is the output database.
type Store struct {
	db *sql.DB
	// MaxBytes and MaxAge are applied by Prune on every Put.
	MaxBytes int64
	MaxAge   time.Duration
	now      func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS outputs (
	handle      TEXT PRIMARY KEY,
	created_at  INTEGER NOT NULL,
	session_id  TEXT NOT NULL DEFAULT '',
	tool_use_id TEXT NOT NULL DEFAULT '',
	tool_name   TEXT NOT NULL DEFAULT '',
	command     TEXT NOT NULL DEFAULT '',
	stream      TEXT NOT NULL DEFAULT '',
	bytes       INTEGER NOT NULL,
	lines       INTEGER NOT NULL,
	body        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS outputs_created ON outputs(created_at);
CREATE VIRTUAL TABLE IF NOT EXISTS chunks USING fts5(
	handle UNINDEXED, first_line UNINDEXED, last_line UNINDEXED, text
);
`

// DefaultPath returns $SWAPOS_STATE_DIR/outputs.db, else
// $XDG_STATE_HOME/swapos/outputs.db, else ~/.local/state/swapos/outputs.db.
func DefaultPath() (string, error) {
	if d := os.Getenv("SWAPOS_STATE_DIR"); d != "" {
		return filepath.Join(d, "outputs.db"), nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "swapos", "outputs.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "swapos", "outputs.db"), nil
}

// Open opens (and creates if needed) the store at path: directory mode 0700,
// file mode 0600, WAL, busy_timeout 5000.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Create the file ourselves so it is never world-readable, even briefly.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	// MkdirAll and O_CREATE only set modes on creation; tighten an existing
	// directory or database that was created with wider permissions.
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db, MaxBytes: DefaultMaxBytes, MaxAge: DefaultMaxAge, now: time.Now}
	if v, err := strconv.ParseInt(os.Getenv("SWAPOS_OUT_MAX_BYTES"), 10, 64); err == nil && v > 0 {
		s.MaxBytes = v
	}
	if d, err := time.ParseDuration(os.Getenv("SWAPOS_OUT_MAX_AGE")); err == nil && d > 0 {
		s.MaxAge = d
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SplitLines splits text into lines; a trailing newline does not add an empty line.
func SplitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

func newHandle() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "out_" + hex.EncodeToString(b[:]), nil
}

// Put stores r in full, indexes it, prunes old data and returns the new handle.
func (s *Store) Put(ctx context.Context, r Record) (string, error) {
	h, err := newHandle()
	if err != nil {
		return "", err
	}
	lines := SplitLines(r.Body)
	created := r.CreatedAt
	if created.IsZero() {
		created = s.now()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outputs(handle, created_at, session_id, tool_use_id, tool_name, command, stream, bytes, lines, body)
		 VALUES(?,?,?,?,?,?,?,?,?,?)`,
		h, created.UnixNano(), r.SessionID, r.ToolUseID, r.ToolName, r.Command, r.Stream,
		len(r.Body), len(lines), r.Body); err != nil {
		return "", err
	}
	for i := 0; i < len(lines); i += chunkLines {
		end := min(i+chunkLines, len(lines))
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO chunks(handle, first_line, last_line, text) VALUES(?,?,?,?)`,
			h, i+1, end, strings.Join(lines[i:end], "\n")); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if err := s.prune(ctx, s.MaxBytes, s.MaxAge, h); err != nil {
		return h, fmt.Errorf("stored %s but prune failed: %w", h, err)
	}
	return h, nil
}

// Get returns the full record.
func (s *Store) Get(ctx context.Context, handle string) (Record, error) {
	var r Record
	var ns int64
	err := s.db.QueryRowContext(ctx,
		`SELECT handle, created_at, session_id, tool_use_id, tool_name, command, stream, bytes, lines, body
		 FROM outputs WHERE handle = ?`, handle).
		Scan(&r.Handle, &ns, &r.SessionID, &r.ToolUseID, &r.ToolName, &r.Command, &r.Stream, &r.Bytes, &r.Lines, &r.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	r.CreatedAt = time.Unix(0, ns)
	return r, nil
}

// Lines returns lines from..to (1-based, inclusive), clamped to the output. An
// empty or inverted range yields "".
func (s *Store) Lines(ctx context.Context, handle string, from, to int) (string, error) {
	r, err := s.Get(ctx, handle)
	if err != nil {
		return "", err
	}
	ls := SplitLines(r.Body)
	from = max(from, 1)
	to = min(to, len(ls))
	if from > to {
		return "", nil
	}
	return strings.Join(ls[from-1:to], "\n"), nil
}

// ftsQuote turns free user text into a safe FTS5 query: every whitespace-separated
// word becomes a quoted phrase (implicit AND), so operators and syntax in the input
// are just text.
func ftsQuote(q string) (string, error) {
	words := strings.Fields(q)
	if len(words) == 0 {
		return "", errors.New("empty search query")
	}
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	return strings.Join(words, " "), nil
}

// Search finds chunks matching all words of query, best first. handle "" searches
// every stored output. limit <= 0 means 10.
func (s *Store) Search(ctx context.Context, handle, query string, limit int) ([]Hit, error) {
	match, err := ftsQuote(query)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}
	q := `SELECT handle, first_line, last_line, snippet(chunks, 3, '[', ']', '…', 16)
	      FROM chunks WHERE chunks MATCH ?`
	args := []any{match}
	if handle != "" {
		q += ` AND handle = ?`
		args = append(args, handle)
	}
	q += ` ORDER BY rank LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.Handle, &h.FirstLine, &h.LastLine, &h.Snippet); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// List returns the newest records without their bodies. limit <= 0 means 20.
func (s *Store) List(ctx context.Context, limit int) ([]Record, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT handle, created_at, session_id, tool_use_id, tool_name, command, stream, bytes, lines
		 FROM outputs ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var ns int64
		if err := rows.Scan(&r.Handle, &ns, &r.SessionID, &r.ToolUseID, &r.ToolName, &r.Command, &r.Stream, &r.Bytes, &r.Lines); err != nil {
			return nil, err
		}
		r.CreatedAt = time.Unix(0, ns)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune deletes outputs older than maxAge, then the oldest ones until the total
// size is at most maxBytes. A zero limit disables that limit.
func (s *Store) Prune(ctx context.Context, maxBytes int64, maxAge time.Duration) error {
	return s.prune(ctx, maxBytes, maxAge, "")
}

type sized struct {
	h string
	b int64
}

// prune never deletes keep (the record just written), even if it alone is over
// the size limit.
func (s *Store) prune(ctx context.Context, maxBytes int64, maxAge time.Duration, keep string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Oldest first.
	rows, err := tx.QueryContext(ctx, `SELECT handle, bytes, created_at FROM outputs ORDER BY created_at, rowid`)
	if err != nil {
		return err
	}
	var all []sized
	var ages []int64
	var total int64
	for rows.Next() {
		var x sized
		var at int64
		if err := rows.Scan(&x.h, &x.b, &at); err != nil {
			rows.Close()
			return err
		}
		all = append(all, x)
		ages = append(ages, at)
		total += x.b
	}
	if err := rows.Close(); err != nil {
		return err
	}

	var doomed []string
	var cutoff int64
	if maxAge > 0 {
		cutoff = s.now().Add(-maxAge).UnixNano()
	}
	for i, x := range all {
		if x.h == keep {
			continue
		}
		old := maxAge > 0 && ages[i] < cutoff
		over := maxBytes > 0 && total > maxBytes
		if old || over {
			doomed = append(doomed, x.h)
			total -= x.b
		}
	}
	for _, h := range doomed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE handle = ?`, h); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM outputs WHERE handle = ?`, h); err != nil {
			return err
		}
	}
	return tx.Commit()
}
