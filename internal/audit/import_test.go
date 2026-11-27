//go:build unix

package audit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fallbackPath(state, job string) string {
	return filepath.Join(state, job, "audit", FallbackFile)
}

func writeFallback(t *testing.T, state, job, body string) {
	t.Helper()
	p := fallbackPath(state, job)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func goodLine(tool string) string {
	return fmt.Sprintf(`{"time":%q,"session_id":"s","tool":%q,"decision":"ask","rules":[],"reason":"r","job_id":"someone-else","unverified":false}`+"\n",
		time.Now().UTC().Format(time.RFC3339), tool)
}

func collect(t *testing.T, state, job string) ([]Record, ImportStats, error) {
	t.Helper()
	var got []Record
	st, err := ImportJobFallback(state, job, func(r Record) error { got = append(got, r); return nil })
	return got, st, err
}

func TestImportMarksUnverifiedAndSetsJob(t *testing.T) {
	state := t.TempDir()
	writeFallback(t, state, "job-1", goodLine("Bash")+"not json\n"+`{"decision":"bogus","time":"2026-01-01T00:00:00Z"}`+"\n\n"+goodLine("Read"))
	got, st, err := collect(t, state, "job-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Imported != 2 || st.Invalid != 2 || len(got) != 2 {
		t.Fatalf("stats %+v, got %d", st, len(got))
	}
	for _, r := range got {
		if r.JobID != "job-1" || !r.Unverified {
			t.Errorf("record %+v: the importer must set job id and unverified (the file claimed otherwise)", r)
		}
	}
}

func TestImportMissingIsFine(t *testing.T) {
	if _, st, err := collect(t, t.TempDir(), "nope"); err != nil || st.Imported != 0 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, _, err := collect(t, filepath.Join(t.TempDir(), "absent"), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestImportRefusesBadJobIDs(t *testing.T) {
	for _, id := range []string{"", ".", "..", "a/b", "../x"} {
		if _, _, err := collect(t, t.TempDir(), id); err == nil {
			t.Errorf("job id %q accepted", id)
		}
	}
}

func TestImportRefusesSymlinks(t *testing.T) {
	state := t.TempDir()
	writeFallback(t, state, "victim", goodLine("Bash"))
	// the file itself is a symlink
	if err := os.MkdirAll(filepath.Join(state, "job-1", "audit"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fallbackPath(state, "victim"), fallbackPath(state, "job-1")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := collect(t, state, "job-1"); err == nil || len(got) != 0 {
		t.Fatalf("symlinked file imported: %v %v", got, err)
	}
	// the audit directory is a symlink to another job's
	if err := os.MkdirAll(filepath.Join(state, "job-2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(state, "victim", "audit"), filepath.Join(state, "job-2", "audit")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := collect(t, state, "job-2"); err == nil || len(got) != 0 {
		t.Fatalf("symlinked dir imported: %v %v", got, err)
	}
	// a job dir that escapes the state dir
	outside := t.TempDir()
	writeFallback(t, outside, "x", goodLine("Bash"))
	if err := os.Symlink(filepath.Join(outside, "x"), filepath.Join(state, "job-3")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := collect(t, state, "job-3"); err == nil || len(got) != 0 {
		t.Fatalf("escaping symlink imported: %v %v", got, err)
	}
}

func TestImportFIFODoesNotBlock(t *testing.T) {
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "job-1", "audit"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fallbackPath(state, "job-1"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, _, err := collect(t, state, "job-1"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO must be refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("import blocked on a FIFO")
	}
}

func TestImportFIFOAsAuditDirDoesNotBlock(t *testing.T) {
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "job-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(state, "job-1", "audit")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// unblock a stuck open when the test ends
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
	done := make(chan error, 1)
	go func() { _, _, err := collect(t, state, "job-1"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO as the audit directory must be refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("import blocked on a FIFO")
	}
}

func TestImportCaps(t *testing.T) {
	state := t.TempDir()
	// line cap
	writeFallback(t, state, "many", strings.Repeat(goodLine("Bash"), MaxImportLines+50))
	got, st, err := collect(t, state, "many")
	if err != nil || !st.Truncated || len(got) != MaxImportLines {
		t.Fatalf("lines: %+v got %d err %v", st, len(got), err)
	}
	// size cap: a file far larger than MaxImportBytes is read only up to it
	big := strings.Repeat("x", 1<<20) + "\n"
	writeFallback(t, state, "big", goodLine("Bash")+strings.Repeat(big, 10)+goodLine("Read"))
	got, st, err = collect(t, state, "big")
	if err != nil || !st.Truncated || len(got) != 1 || st.Invalid == 0 {
		t.Fatalf("size: %+v got %d err %v", st, len(got), err)
	}
	// an over-long line is invalid but the next line is still read
	writeFallback(t, state, "long", strings.Repeat("y", MaxImportLine+10)+"\n"+goodLine("Read"))
	got, st, err = collect(t, state, "long")
	if err != nil || st.Invalid != 1 || len(got) != 1 {
		t.Fatalf("long line: %+v got %d err %v", st, len(got), err)
	}
}

func TestImportSinkErrorCountsInvalid(t *testing.T) {
	state := t.TempDir()
	writeFallback(t, state, "j", goodLine("Bash"))
	st, err := ImportJobFallback(state, "j", func(Record) error { return errors.New("disk full") })
	if err != nil || st.Imported != 0 || st.Invalid != 1 {
		t.Fatalf("%+v %v", st, err)
	}
}
