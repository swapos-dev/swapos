package claude

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

// Usage is the context size of a session as of its latest assistant turn.
type Usage struct {
	Tokens int64     // input + cache creation + cache read + output of that turn
	Window int64     // context window of Model
	Model  string    // model id of that turn
	At     time.Time // timestamp of that turn (zero if the entry had none)
}

// Ratio returns Tokens/Window, or 0 when the window is unknown.
func (u Usage) Ratio() float64 {
	if u.Window <= 0 {
		return 0
	}
	return float64(u.Tokens) / float64(u.Window)
}

const (
	defaultWindow int64 = 200_000
	longWindow    int64 = 1_000_000
	// usageTail is how much of a transcript ContextUsage reads first.
	usageTail = 4 << 20
)

// DefaultWindows returns the built-in per-model window overrides. It is empty:
// the window comes from the "[1m]" suffix rule or the 200k default. Callers
// copy and extend it with exact model ids from their config.
func DefaultWindows() map[string]int64 { return map[string]int64{} }

// windowFor resolves a model's context window: exact id in windows, then a
// "[1m]" suffix, then 200k. The table is a guess; see docs/context-guard.md.
func windowFor(model string, windows map[string]int64) int64 {
	if w, ok := windows[model]; ok && w > 0 {
		return w
	}
	if strings.Contains(model, "[1m]") {
		return longWindow
	}
	return defaultWindow
}

// ContextUsage returns the latest main-chain assistant usage in a transcript.
// It reads the last 4 MiB and only scans the whole file when that tail holds no
// usage entry. No usage at all is not an error: the zero Usage is returned.
func ContextUsage(transcriptPath string, windows map[string]int64) (Usage, error) {
	return contextUsage(func() (*os.File, os.FileInfo, error) { return openUntrusted(transcriptPath) }, windows)
}

func contextUsage(open func() (*os.File, os.FileInfo, error), windows map[string]int64) (Usage, error) {
	f, info, err := open()
	if err != nil {
		return Usage{}, err
	}
	defer f.Close()
	size := info.Size()
	off := int64(0)
	if size > usageTail {
		off = size - usageTail
	}
	u, found, err := scanUsage(io.NewSectionReader(f, off, size-off), off > 0, windows)
	if err != nil || found || off == 0 {
		return u, err
	}
	// No usage in the tail: scan further back, streamed, but never more than the
	// last DefaultMaxWindow bytes (the file is job-written).
	off = max(0, size-DefaultMaxWindow)
	u, _, err = scanUsage(io.NewSectionReader(f, off, size-off), off > 0, windows)
	return u, err
}

// scanUsage reads lines from r and keeps the last usage entry. dropFirst drops
// the first line, which is partial when r starts mid-file.
func scanUsage(r io.Reader, dropFirst bool, windows map[string]int64) (Usage, bool, error) {
	br := bufio.NewReaderSize(r, 256<<10)
	var best Usage
	found := false
	for {
		line, tooLong, err := readLineCapped(br, maxLine) // job-written: skip huge lines
		if len(line) > 0 || tooLong {
			if dropFirst {
				dropFirst = false
			} else if e, ok := parseEntry(bytes.TrimSpace(line)); ok && !tooLong {
				if n := e.contextTokens(); n > 0 {
					ts, _ := e.time()
					best = Usage{Tokens: n, Model: e.Message.Model, At: ts, Window: windowFor(e.Message.Model, windows)}
					found = true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return best, found, nil
		}
		if err != nil {
			return best, found, err
		}
	}
}
