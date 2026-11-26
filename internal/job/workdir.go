package job

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
)

// Workdir is the resolved working directory of a job as the daemon saw it when
// the job first started: the path with symlinks resolved, and the device and
// inode of that directory. Containment checks for child jobs (ADR-0014 §6) use
// this record, not whatever the path resolves to later.
type Workdir struct {
	Path     string
	Dev, Ino uint64
}

// SaveWorkdir stores the record of a job. An existing record is kept: the first
// start decides.
func (s *Store) SaveWorkdir(ctx context.Context, jobID string, w Workdir) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO workdirs (job_id, path, dev, ino) VALUES (?, ?, ?, ?)`,
		jobID, w.Path, int64(w.Dev), int64(w.Ino))
	return err
}

// Workdir returns the record of a job, or ErrNotFound if the job never started.
func (s *Store) Workdir(ctx context.Context, jobID string) (Workdir, error) {
	var w Workdir
	var dev, ino int64
	err := s.db.QueryRowContext(ctx, `SELECT path, dev, ino FROM workdirs WHERE job_id = ?`, jobID).Scan(&w.Path, &dev, &ino)
	if errors.Is(err, sql.ErrNoRows) {
		return Workdir{}, ErrNotFound
	}
	if err != nil {
		return Workdir{}, err
	}
	w.Dev, w.Ino = uint64(dev), uint64(ino)
	return w, nil
}

// WithinDir reports whether path is dir or below it (both absolute and cleaned).
func WithinDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
