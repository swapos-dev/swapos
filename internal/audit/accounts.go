package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"
)

// AccountsFile is the log of operator calls on the account routes, inside
// <state_dir>/audit/.
const AccountsFile = "accounts.jsonl"

// AccountRecord is one call of a mutating account route (drain, undrain,
// refresh, expires, unlimit, switch), whatever its outcome. It names who asked
// (the peer's uid and pid from SO_PEERCRED; -1 when unknown) and holds no
// credentials.
type AccountRecord struct {
	Time    time.Time `json:"time"`
	Route   string    `json:"route"`
	Account string    `json:"account,omitempty"`
	Job     string    `json:"job,omitempty"`
	PeerUID int64     `json:"peer_uid"`
	PeerPID int64     `json:"peer_pid"`
	// Result is "ok" or "error"; Status is the HTTP status answered.
	Result string `json:"result"`
	Status int    `json:"status"`
	// Detail is the request's own parameters (e.g. the requested strategy).
	Detail string `json:"detail,omitempty"`
}

// AccountLog appends AccountRecords to <dir>/accounts.jsonl: owner-only, created
// with O_NOFOLLOW, one write per line, safe for concurrent use.
type AccountLog struct {
	mu sync.Mutex
	w  *Writer
}

// OpenAccounts creates dir (0700) and opens its accounts.jsonl for appending.
func OpenAccounts(dir string) (*AccountLog, error) {
	f, err := openAppend(filepath.Join(dir, AccountsFile))
	if err != nil {
		return nil, err
	}
	return &AccountLog{w: &Writer{f: f}}, nil
}

// AppendAccount writes one record; the time is stored in UTC.
func (l *AccountLog) AppendAccount(r AccountRecord) error {
	r.Time = r.Time.UTC()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.w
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

// Close closes the file.
func (l *AccountLog) Close() error { return l.w.Close() }
