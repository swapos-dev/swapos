package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// Limits for importing a job-written fallback file (ADR-0014 §2, §6). The file
// is untrusted input: the job can write anything into it.
const (
	MaxImportBytes = 8 << 20  // the file is read up to this size; the rest is ignored
	MaxImportLines = 20000    // lines examined; the rest are ignored
	MaxImportLine  = 64 << 10 // a longer line is invalid
)

// ImportStats says what ImportJobFallback did.
type ImportStats struct {
	Imported  int  // records handed to the sink
	Invalid   int  // lines skipped: not JSON, failed Validate, too long, sink error
	Truncated bool // the size or line cap was hit; later data was not read
}

// ImportJobFallback reads <jobStateDir>/<jobID>/audit/policy-fallback.jsonl and
// passes each valid record to sink, marked Unverified and with JobID set to
// jobID (whatever the file claimed is overwritten). A missing file is not an
// error. The file is opened through an os.Root of jobStateDir (no path
// component may leave it) with O_NOFOLLOW|O_NONBLOCK and must be a regular file;
// it is read up to MaxImportBytes and MaxImportLines lines, and every invalid
// line is counted and skipped. The daemon calls this when the job ends, with
// the daemon audit log's Append as sink.
func ImportJobFallback(jobStateDir, jobID string, sink func(Record) error) (ImportStats, error) {
	var st ImportStats
	if jobID == "" || jobID == "." || jobID == ".." || strings.ContainsAny(jobID, "/\\\x00") || len(jobID) > MaxID {
		return st, fmt.Errorf("audit: invalid job id %q", jobID)
	}
	root, err := os.OpenRoot(jobStateDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("audit: import: %w", err)
	}
	defer root.Close()
	// Nest the roots: <job-id> and then audit are each opened as their own os.Root,
	// so a symlink in the job-writable part can only point inside the directory
	// that holds it, never to another job's tree. (<job-id> itself is made by the
	// daemon in a directory the job cannot write.)
	jobRoot, err := root.OpenRoot(jobID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("audit: import %s: %w", jobID, err)
	}
	defer jobRoot.Close()
	// The job makes "audit": a plain OpenRoot of the name would block on a FIFO
	// there. With the trailing "." it must be a directory.
	auditRoot, err := jobRoot.OpenRoot("audit" + string(os.PathSeparator) + ".")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("audit: import %s: %w", jobID, err)
	}
	defer auditRoot.Close()
	f, err := auditRoot.OpenFile(FallbackFile, os.O_RDONLY|noFollow|nonBlock, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("audit: import %s: %w", jobID, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return st, fmt.Errorf("audit: import %s: %w", jobID, err)
	}
	if !fi.Mode().IsRegular() {
		return st, fmt.Errorf("audit: import %s: fallback file is not a regular file", jobID)
	}
	if fi.Size() > MaxImportBytes {
		st.Truncated = true
	}
	br := bufio.NewReaderSize(io.LimitReader(f, MaxImportBytes), 64<<10)
	for lines := 0; ; {
		line, tooLong, rerr := readCappedLine(br, MaxImportLine)
		if len(line) > 0 || tooLong {
			if lines++; lines > MaxImportLines {
				st.Truncated = true
				return st, nil
			}
			var rec Record
			switch {
			case tooLong:
				st.Invalid++
			case json.Unmarshal(line, &rec) != nil:
				st.Invalid++
			default:
				rec.JobID, rec.Unverified = jobID, true
				rec.Clamp()
				if rec.Validate() != nil || sink(rec) != nil {
					st.Invalid++
				} else {
					st.Imported++
				}
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				return st, fmt.Errorf("audit: import %s: %w", jobID, rerr)
			}
			return st, nil
		}
	}
}

// readCappedLine reads one line without its newline, holding at most max bytes; a
// longer line is consumed whole and reported with tooLong.
func readCappedLine(br *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, isPrefix, e := br.ReadLine()
		if e != nil {
			return line, tooLong, e
		}
		if !tooLong {
			if len(line)+len(chunk) > max {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if !isPrefix {
			return line, tooLong, nil
		}
	}
}
