package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// maxLine bounds one JSONL line; a longer one is skipped as malformed.
const maxLine = 256 << 10

// Filter selects records. Zero values mean "any" / "no limit".
type Filter struct {
	Session  string
	Decision string
	Since    time.Time // only records at or after this time
	Limit    int       // keep the newest Limit records
}

// Result is what Read returns: records oldest first, and how many lines were skipped.
type Result struct {
	Records []Record `json:"records"`
	Skipped int      `json:"skipped"`
}

// Read loads policy.jsonl and policy-fallback.jsonl from dir, skips (and counts)
// malformed or invalid lines, applies f, merges by time (newest last) and keeps
// the newest f.Limit. Missing files are not an error.
func Read(dir string, f Filter) (Result, error) {
	res := Result{Records: []Record{}}
	for _, name := range []string{DaemonFile, FallbackFile} {
		skipped, err := readFile(filepath.Join(dir, name), f, &res.Records)
		res.Skipped += skipped
		if err != nil {
			return res, err
		}
	}
	sort.SliceStable(res.Records, func(i, j int) bool { return res.Records[i].Time.Before(res.Records[j].Time) })
	if f.Limit > 0 && len(res.Records) > f.Limit {
		res.Records = res.Records[len(res.Records)-f.Limit:]
	}
	return res, nil
}

func readFile(path string, f Filter, out *[]Record) (skipped int, err error) {
	fh, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer fh.Close()
	br := bufio.NewReaderSize(fh, 64<<10)
	for {
		line, tooLong, rerr := readLine(br)
		if len(line) > 0 || tooLong {
			var r Record
			switch {
			case tooLong, json.Unmarshal(line, &r) != nil, r.Validate() != nil:
				skipped++
			case f.keeps(&r):
				*out = append(*out, r)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return skipped, nil
			}
			return skipped, rerr
		}
	}
}

// readLine returns the next line without its newline. A line over maxLine is
// consumed and reported as tooLong.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		part, err := br.ReadSlice('\n')
		if !tooLong && len(line)+len(part) > maxLine {
			tooLong, line = true, nil
		}
		if !tooLong {
			line = append(line, part...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(line) > 0 && line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		return line, tooLong, err
	}
}

func (f Filter) keeps(r *Record) bool {
	return (f.Session == "" || r.SessionID == f.Session) &&
		(f.Decision == "" || r.Decision == f.Decision) &&
		(f.Since.IsZero() || !r.Time.Before(f.Since))
}
