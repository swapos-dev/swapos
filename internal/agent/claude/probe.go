// Package claude observes Claude Code jobs for the supervisor (ADR-0004 spike 2,
// ADR-0006 §3). The probe reads the session transcript incrementally and turns
// it into an Observation. It never logs or returns transcript content, only
// derived fields.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// ProbeConfig injects everything the probe needs from the system.
type ProbeConfig struct {
	// Locate returns the main transcript path <store>/<slug>/<session>.jsonl.
	// Sub-agent transcripts live in <store>/<slug>/<session>/subagents/.
	Locate func(j *job.Job) (string, error)
	// Alive reports whether the job's process tree is alive.
	Alive func(j *job.Job) (bool, error)
	// Stats returns cumulative cgroup CPU (µs) and I/O (bytes) counters.
	Stats func(j *job.Job) (cpuUsec, ioBytes uint64, err error)
	// WaitingOnChild reports whether the job is blocked on a child job (optional).
	WaitingOnChild func(j *job.Job) bool

	Clock clock.Clock
	// BusyCPUFraction is the share of one CPU between two observations that
	// counts as busy. Default 0.05.
	BusyCPUFraction float64
	// MaxTail is the read-chunk size and the amount read from a transcript the
	// first time it is seen. Default 1 MiB.
	MaxTail int
	// Windows overrides the context window per exact model id (see ContextUsage).
	Windows map[string]int64
	// HandoffFile returns where the agent writes its handoff for a session
	// (ctxguard.HandoffPath); optional. A non-empty file sets HandoffReady.
	HandoffFile func(session string) (string, error)
}

// SubagentEnd describes a sub-agent that ended on a usage limit.
type SubagentEnd struct {
	AgentID   string
	ToolUseID string // the parent's tool_use that started it
	Reason    string
}

// Probe implements supervisor.Probe for Claude Code jobs.
type Probe struct {
	cfg  ProbeConfig
	mu   sync.Mutex
	jobs map[string]*jobState
}

var _ supervisor.Probe = (*Probe)(nil)

// NewProbe returns a probe with defaults applied.
func NewProbe(cfg ProbeConfig) *Probe {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.BusyCPUFraction <= 0 {
		cfg.BusyCPUFraction = 0.05
	}
	if cfg.MaxTail <= 0 {
		cfg.MaxTail = 1 << 20
	}
	return &Probe{cfg: cfg, jobs: map[string]*jobState{}}
}

type statSample struct {
	cpu, io uint64
	at      time.Time
	ok      bool
}

type jobState struct {
	mu     sync.Mutex
	path   string
	subDir string
	files  map[string]*fileState
	stat   statSample
}

type fileState struct {
	info      os.FileInfo
	off       int64
	skipFirst bool // started mid-file: drop the first (partial) line
	mtime     time.Time
	lastProg  time.Time
	limit     bool
	resetAt   time.Time
	pending   map[string]time.Time // tool_use id -> timestamp, no result yet
	ctxTokens int64                // latest main-chain usage seen (main file only)
	ctxModel  string
	ctxTried  bool // ContextUsage fallback already ran for this file
}

func newFileState() *fileState { return &fileState{pending: map[string]time.Time{}} }

func (p *Probe) state(id string) *jobState {
	p.mu.Lock()
	defer p.mu.Unlock()
	js := p.jobs[id]
	if js == nil {
		js = &jobState{files: map[string]*fileState{}}
		p.jobs[id] = js
	}
	return js
}

// Forget drops all state kept for a job.
func (p *Probe) Forget(jobID string) {
	p.mu.Lock()
	delete(p.jobs, jobID)
	p.mu.Unlock()
}

// Observe implements supervisor.Probe.
func (p *Probe) Observe(_ context.Context, j *job.Job) (supervisor.Observation, error) {
	return p.observe(j)
}

func (p *Probe) observe(j *job.Job) (supervisor.Observation, error) {
	var obs supervisor.Observation
	if p.cfg.Alive != nil {
		alive, err := p.cfg.Alive(j)
		if err != nil {
			return obs, err
		}
		obs.ProcessAlive = alive
	}
	if p.cfg.WaitingOnChild != nil {
		obs.WaitingOnChild = p.cfg.WaitingOnChild(j)
	}
	js := p.state(j.ID)
	js.mu.Lock()
	defer js.mu.Unlock()
	now := p.cfg.Clock.Now()
	obs.Busy = p.busy(js, j, now)

	path, err := p.cfg.Locate(j)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return obs, nil
		}
		return obs, err
	}
	if path != js.path {
		js.path, js.files = path, map[string]*fileState{}
		js.subDir = filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	}
	main := js.file(path)
	if err := p.read(main, path, true, now); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return obs, nil
		}
		return obs, err
	}
	if ents, err := os.ReadDir(js.subDir); err == nil {
		for _, de := range ents {
			n := de.Name()
			if de.IsDir() || !strings.HasPrefix(n, "agent-") || !strings.HasSuffix(n, ".jsonl") {
				continue
			}
			sp := filepath.Join(js.subDir, n)
			_ = p.read(js.file(sp), sp, false, now) // a sub-agent file vanishing is not an error
		}
	}

	var best, mtime time.Time
	for _, f := range js.files {
		if f.lastProg.After(best) {
			best = f.lastProg
		}
		if f.mtime.After(mtime) {
			mtime = f.mtime
		}
	}
	if best.IsZero() {
		best = mtime
	}
	obs.LastProgress = best
	obs.LimitHit, obs.ResetAt = main.limit, main.resetAt
	if main.ctxTokens == 0 && !main.ctxTried {
		// The tail read held no usage entry: look further back, once.
		main.ctxTried = true
		if u, err := ContextUsage(path, p.cfg.Windows); err == nil && u.Tokens > 0 {
			main.ctxTokens, main.ctxModel = u.Tokens, u.Model
		}
	}
	if main.ctxTokens > 0 {
		obs.ContextTokens = main.ctxTokens
		obs.ContextWindow = windowFor(main.ctxModel, p.cfg.Windows)
	}
	if p.cfg.HandoffFile != nil && j.Session != "" {
		if hp, err := p.cfg.HandoffFile(j.Session); err == nil {
			if fi, err := os.Stat(hp); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
				obs.HandoffReady = true
			}
		}
	}
	// The oldest open call decides ToolStartedAt, so tool_timeout counts from
	// the call that has waited longest.
	for _, t := range main.pending {
		if !obs.ToolRunning || t.Before(obs.ToolStartedAt) {
			obs.ToolStartedAt = t
		}
		obs.ToolRunning = true
	}
	return obs, nil
}

func (js *jobState) file(path string) *fileState {
	f := js.files[path]
	if f == nil {
		f = newFileState()
		js.files[path] = f
	}
	return f
}

// busy compares the cgroup counters with the previous observation.
func (p *Probe) busy(js *jobState, j *job.Job, now time.Time) bool {
	if p.cfg.Stats == nil {
		return false
	}
	cpu, io, err := p.cfg.Stats(j)
	if err != nil {
		return false
	}
	prev := js.stat
	js.stat = statSample{cpu: cpu, io: io, at: now, ok: true}
	if !prev.ok {
		return false
	}
	if io > prev.io {
		return true
	}
	dw := now.Sub(prev.at).Microseconds()
	if cpu >= prev.cpu && dw > 0 {
		return float64(cpu-prev.cpu)/float64(dw) >= p.cfg.BusyCPUFraction
	}
	return false
}

// read consumes the bytes appended to path since the last call.
func (p *Probe) read(fs_ *fileState, path string, isMain bool, now time.Time) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fs_.info != nil && (!os.SameFile(fs_.info, info) || info.Size() < fs_.off) {
		*fs_ = *newFileState()
	}
	fs_.mtime = info.ModTime()
	maxTail := int64(p.cfg.MaxTail)
	if fs_.info == nil && info.Size() > maxTail {
		fs_.off, fs_.skipFirst = info.Size()-maxTail, true
	}
	fs_.info = info

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		remaining := info.Size() - fs_.off
		if remaining <= 0 {
			return nil
		}
		buf := make([]byte, min(maxTail, remaining))
		n, rerr := f.ReadAt(buf, fs_.off)
		if n == 0 {
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return rerr
			}
			return nil
		}
		chunk := buf[:n]
		last := bytes.LastIndexByte(chunk, '\n')
		if last < 0 {
			if int64(n) == maxTail { // a single line larger than the cap: skip it
				fs_.off += int64(n)
				fs_.skipFirst = false
				continue
			}
			return nil // partial last line: wait for the rest
		}
		complete := chunk[:last+1]
		if fs_.skipFirst {
			complete = complete[bytes.IndexByte(complete, '\n')+1:]
			fs_.skipFirst = false
		}
		for _, line := range bytes.Split(complete, []byte{'\n'}) {
			if e, ok := parseEntry(bytes.TrimSpace(line)); ok {
				fs_.apply(&e, isMain, now)
			}
		}
		fs_.off += int64(last + 1)
	}
}

// apply folds one transcript entry into the file state.
func (f *fileState) apply(e *entry, isMain bool, now time.Time) {
	ts, hasTS := e.time()
	conv := e.Type == "user" || e.Type == "assistant"
	if conv && hasTS && ts.After(f.lastProg) {
		f.lastProg = ts
	}
	if !conv {
		return
	}
	if !hasTS {
		ts = now
	}
	blocks, text := e.content()
	if isMain {
		if n := e.contextTokens(); n > 0 {
			f.ctxTokens, f.ctxModel = n, e.Message.Model
		}
	}
	if e.Type == "assistant" {
		if e.isLimit() {
			f.limit = true
			f.resetAt = time.Time{}
			if t, ok := e.resetsAt(); ok {
				f.resetAt = t
			} else if t, ok := parseResetText(text, ts); ok {
				f.resetAt = t
			}
			return
		}
		if e.Message != nil && e.Message.Model != "<synthetic>" {
			f.limit, f.resetAt = false, time.Time{}
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID != "" {
				f.pending[b.ID] = ts
			}
		}
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			delete(f.pending, b.ToolUseID)
		}
	}
}

// readToolUseID reads the parent's tool_use id from agent-<id>.meta.json.
func readToolUseID(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var m struct {
		ToolUseID string `json:"toolUseId"`
	}
	_ = json.Unmarshal(b, &m)
	return m.ToolUseID
}

// EndedSubagents lists sub-agents of the job whose transcript currently ends
// on a usage limit, so the runtime can tell the resumed parent.
func (p *Probe) EndedSubagents(jobID string) []SubagentEnd {
	p.mu.Lock()
	js := p.jobs[jobID]
	p.mu.Unlock()
	if js == nil {
		return nil
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	var out []SubagentEnd
	for path, f := range js.files {
		base := filepath.Base(path)
		if path == js.path || !f.limit || !strings.HasPrefix(base, "agent-") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl")
		out = append(out, SubagentEnd{AgentID: id, ToolUseID: readToolUseID(filepath.Join(js.subDir, "agent-"+id+".meta.json")), Reason: "usage_limit"})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].AgentID < out[k].AgentID })
	return out
}
