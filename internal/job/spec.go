package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// RunSpec describes how to run a job: what the agent process is given. It is
// stored with the job so that the daemon can start, resume and retry it after a
// restart. The daemon adapts it to the agent runtime's own spec type.
type RunSpec struct {
	Dir          string   `json:"dir"`    // working directory (the project)
	Prompt       string   `json:"prompt"` // first prompt of a new session
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"effort,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	ExtraEnv     []string `json:"extra_env,omitempty"` // KEY=VALUE
	// InsideParent marks a child submitted over the job socket: at every start
	// the daemon re-checks that Dir is inside the parent's recorded working
	// directory (ADR-0014 §6). The job socket sets it; it only ever restricts.
	InsideParent bool `json:"inside_parent,omitempty"`

	// Resource limits; zero means no limit. Same meaning as cgroup.Limits.
	CPU       float64 `json:"cpu,omitempty"`        // cores, e.g. 2
	MemoryMax uint64  `json:"memory_max,omitempty"` // bytes
	SwapMax   uint64  `json:"swap_max,omitempty"`   // bytes
	NoSwap    bool    `json:"no_swap,omitempty"`
	PidsMax   uint64  `json:"pids_max,omitempty"`
}

// SaveSpec stores (or replaces) the run spec of an existing job.
func (s *Store) SaveSpec(ctx context.Context, jobID string, spec RunSpec) error {
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR REPLACE INTO specs (job_id, spec) VALUES (?, ?)`, jobID, string(b))
	return err
}

// Spec returns the run spec of a job, or ErrNotFound if none was saved.
func (s *Store) Spec(ctx context.Context, jobID string) (RunSpec, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT spec FROM specs WHERE job_id = ?`, jobID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return RunSpec{}, ErrNotFound
	}
	if err != nil {
		return RunSpec{}, err
	}
	var spec RunSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return RunSpec{}, fmt.Errorf("job %s: corrupt spec: %w", jobID, err)
	}
	return spec, nil
}

// SaveWithSpec inserts a new job, its events and its run spec in one
// transaction. It fails if the id already exists.
func (s *Store) SaveWithSpec(ctx context.Context, j *Job, spec RunSpec, events ...Event) error {
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveTx(ctx, tx, j, events); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO specs (job_id, spec) VALUES (?, ?)`, j.ID, string(b)); err != nil {
		return err
	}
	return tx.Commit()
}
