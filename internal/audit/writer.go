package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// File names inside <state_dir>/audit/.
const (
	DaemonFile   = "policy.jsonl"          // written by swaposd
	FallbackFile = "policy-fallback.jsonl" // written by hooks when the daemon is unreachable
)

// Writer appends records to one JSONL file. It is safe for concurrent use.
type Writer struct {
	mu sync.Mutex
	f  *os.File
}

// NewWriter opens path for appending (O_APPEND|O_CREATE|O_WRONLY, mode 0600),
// creating the parent directory with mode 0700. A symlink at path is refused.
func NewWriter(path string) (*Writer, error) {
	f, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	return &Writer{f: f}, nil
}

// openAppend opens path for appending as NewWriter does.
func openAppend(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if noFollow == 0 { // platform without O_NOFOLLOW: best effort
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("audit: %s is a symlink", path)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|noFollow, 0o600)
	if err != nil {
		return nil, fmt.Errorf("audit: open %s: %w", path, err)
	}
	return f, nil
}

// Write appends r as one line, in a single write call. The time is stored in UTC.
func (w *Writer) Write(r Record) error {
	r.Time = r.Time.UTC()
	if r.Rules == nil {
		r.Rules = []Rule{}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return errors.New("audit: writer is closed")
	}
	n, err := w.f.Write(b)
	if err == nil && n < len(b) {
		err = fmt.Errorf("audit: short write (%d of %d bytes)", n, len(b))
	}
	return err
}

// Close closes the file. Further writes fail.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// Log is the daemon's view of the audit directory: it appends to DaemonFile and
// reads both files.
type Log struct {
	dir string
	w   *Writer
}

// Open creates dir (0700) and opens <dir>/policy.jsonl for appending.
func Open(dir string) (*Log, error) {
	w, err := NewWriter(filepath.Join(dir, DaemonFile))
	if err != nil {
		return nil, err
	}
	return &Log{dir: dir, w: w}, nil
}

// Append writes one record.
func (l *Log) Append(r Record) error { return l.w.Write(r) }

// Read returns the matching records of both files.
func (l *Log) Read(f Filter) (Result, error) { return Read(l.dir, f) }

// Close closes the file.
func (l *Log) Close() error { return l.w.Close() }
