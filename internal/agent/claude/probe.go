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
	"github.com/swapos-dev/swapos/internal/ledger"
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
	// RunStartedAt returns when the job's current run began, or zero when that is
	// not known (optional). A limit entry or an unanswered tool call that is older
	// belongs to an earlier run and is ignored.
	RunStartedAt func(j *job.Job) time.Time

	Clock clock.Clock
	// BusyCPUFraction is the share of one CPU between two observations that
	// counts as busy. Default 0.05.
	BusyCPUFraction float64
	// MaxTail is the read-chunk size and the amount read from a transcript the
	// first time it is seen. Default 1 MiB.
	MaxTail int
	// MaxWindow is the most of a transcript the probe reads: the last MaxWindow
	// bytes (ADR-0014 §5). Default DefaultMaxWindow (64 MiB).
	MaxWindow int64
	// StoreRoot is the session store directory ("projects"). When set, transcripts,
	// sub-agent files and meta files are opened through os.Root below it, one
	// directory at a time, so a symlinked <slug> or <session> directory cannot
	// redirect a read (ADR-0014 §2). Locate's paths must lie below it. When empty
	// (tests, no isolation) the paths are opened directly, O_NOFOLLOW on the last
	// element only.
	StoreRoot string
	// Windows overrides the context window per exact model id (see ContextUsage).
	Windows map[string]int64
	// OpenHandoff, when set, opens the agent's handoff file for a session itself
	// (without a path the probe could be redirected through: Runtime.OpenHandoff)
	// and takes precedence over HandoffFile. The caller closes the file.
	OpenHandoff func(session string) (*os.File, os.FileInfo, error)
	// HandoffFile returns where the agent writes its handoff for a session
	// (ctxguard.HandoffPath); optional. A non-empty file sets HandoffReady.
	HandoffFile func(session string) (string, error)
	// Ledger, when set, receives every new transcript line (main and sub-agent) as
	// the probe reads it, and is flushed at the end of each Observe (SWAPOS-23).
	Ledger *ledger.Store
}

// MaxTranscriptReset caps a reset time read from a transcript: a job can write a
// limit entry itself, so it may park only itself, and for at most this long.
const MaxTranscriptReset = 7 * 24 * time.Hour

// runStartSlack is how much earlier than the run's start stamp an entry of that
// run may be dated: the stamp is taken after the process was spawned.
const runStartSlack = 2 * time.Second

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
	if cfg.MaxWindow <= 0 {
		cfg.MaxWindow = DefaultMaxWindow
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
	inert     bool // a conversation entry that is not progress was seen
	limit     bool
	limitAt   time.Time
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
	if p.cfg.Ledger != nil {
		p.cfg.Ledger.Forget(jobID)
	}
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
	obs.Busy, obs.ActivityPending = p.busy(js, j, now)
	if p.cfg.Ledger != nil && p.cfg.Ledger.TakeLost(j.ID) {
		// The ledger was evicted unsaved: start over from the transcript's tail,
		// or the lines already read would never reach it again.
		js.files = map[string]*fileState{}
	}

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
	if err := p.read(j.ID, main, path, true, now); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return obs, nil
		}
		return obs, err
	}
	for _, n := range p.subagentNames(js) {
		sp := filepath.Join(js.subDir, n)
		if js.files[sp] == nil && len(js.files) > maxSubagentFiles {
			break // the cap holds the memory a job can make us keep
		}
		_ = p.read(j.ID, js.file(sp), sp, false, now) // a sub-agent file vanishing is not an error
	}
	if p.cfg.Ledger != nil {
		_ = p.cfg.Ledger.Flush(j.ID) // errors reach Ledger.OnError; observing goes on
	}

	var best, mtime time.Time
	inert := false
	for _, f := range js.files {
		inert = inert || f.inert
		if f.lastProg.After(best) {
			best = f.lastProg
		}
		if f.mtime.After(mtime) {
			mtime = f.mtime
		}
	}
	// The write time stands in only for a transcript without conversation entries:
	// otherwise a launch that merely recorded its prompt would count.
	if best.IsZero() && !inert {
		best = mtime
	}
	obs.LastProgress = best
	// What an earlier run left unfinished says nothing about this one: until the
	// resumed agent answers, the transcript still ends with it.
	var runFrom time.Time
	if p.cfg.RunStartedAt != nil {
		if at := p.cfg.RunStartedAt(j); !at.IsZero() {
			runFrom = at.Add(-runStartSlack)
		}
	}
	if main.limit && !main.limitAt.Before(runFrom) {
		obs.LimitHit, obs.ResetAt = true, main.resetAt
	}
	if main.ctxTokens == 0 && !main.ctxTried {
		// The tail read held no usage entry: look further back, once.
		main.ctxTried = true
		if u, err := contextUsage(func() (*os.File, os.FileInfo, error) { return p.open(path) }, p.cfg.Windows); err == nil && u.Tokens > 0 {
			main.ctxTokens, main.ctxModel = u.Tokens, u.Model
		}
	}
	if main.ctxTokens > 0 {
		obs.ContextTokens = main.ctxTokens
		obs.ContextWindow = windowFor(main.ctxModel, p.cfg.Windows)
	}
	if p.cfg.OpenHandoff != nil && j.Session != "" {
		if f, fi, err := p.cfg.OpenHandoff(j.Session); err == nil {
			f.Close()
			obs.HandoffReady = fi.Size() > 0
		}
	} else if p.cfg.HandoffFile != nil && j.Session != "" {
		if hp, err := p.cfg.HandoffFile(j.Session); err == nil {
			if f, fi, err := openUntrusted(hp); err == nil {
				f.Close()
				obs.HandoffReady = fi.Size() > 0
			}
		}
	}
	// The oldest open call decides ToolStartedAt, so tool_timeout counts from
	// the call that has waited longest.
	for _, t := range main.pending {
		if t.Before(runFrom) {
			continue
		}
		if !obs.ToolRunning || t.Before(obs.ToolStartedAt) {
			obs.ToolStartedAt = t
		}
		obs.ToolRunning = true
	}
	return obs, nil
}

// open opens a job-written file (see ProbeConfig.StoreRoot).
func (p *Probe) open(path string) (*os.File, os.FileInfo, error) {
	if p.cfg.StoreRoot != "" {
		return openUnder(p.cfg.StoreRoot, path)
	}
	return openUntrusted(path)
}

// subagentNames lists agent-*.jsonl regular files of the job's sub-agent
// directory. The directory is job-writable: it is opened without following
// symlinks, read in batches, and at most maxSubagentScan entries are examined
// and maxSubagentFiles names returned. Entries that are not regular files
// (FIFOs, symlinks, directories) are skipped without being opened.
func (p *Probe) subagentNames(js *jobState) []string {
	d, err := openDir(p.cfg.StoreRoot, js.subDir)
	if err != nil {
		return nil
	}
	defer d.Close()
	var names []string
	for scanned := 0; scanned < maxSubagentScan && len(names) < maxSubagentFiles; {
		ents, err := d.ReadDir(128)
		for _, de := range ents {
			scanned++
			n := de.Name()
			if de.Type().IsRegular() && strings.HasPrefix(n, "agent-") && strings.HasSuffix(n, ".jsonl") && len(names) < maxSubagentFiles {
				names = append(names, n)
			}
		}
		if err != nil { // io.EOF or a read error: stop either way
			break
		}
	}
	sort.Strings(names)
	return names
}

func (js *jobState) file(path string) *fileState {
	f := js.files[path]
	if f == nil {
		f = newFileState()
		js.files[path] = f
	}
	return f
}

// busy compares the cgroup counters with the previous observation. pending means
// there is none yet to compare with. Counters that cannot be read give neither.
func (p *Probe) busy(js *jobState, j *job.Job, now time.Time) (busy, pending bool) {
	if p.cfg.Stats == nil {
		return false, false
	}
	cpu, io, err := p.cfg.Stats(j)
	if err != nil {
		return false, false
	}
	prev := js.stat
	js.stat = statSample{cpu: cpu, io: io, at: now, ok: true}
	if !prev.ok {
		return false, true
	}
	if io > prev.io {
		return true, false
	}
	dw := now.Sub(prev.at).Microseconds()
	if cpu >= prev.cpu && dw > 0 {
		return float64(cpu-prev.cpu)/float64(dw) >= p.cfg.BusyCPUFraction, false
	}
	return false, false
}

// read consumes the bytes appended to path since the last call.
func (p *Probe) read(jobID string, fs_ *fileState, path string, isMain bool, now time.Time) error {
	f, info, err := p.open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if fs_.info != nil && (!os.SameFile(fs_.info, info) || info.Size() < fs_.off) {
		*fs_ = *newFileState()
	}
	// A job can date its file ahead: such a time counts as the moment it was first
	// seen, once.
	if m := info.ModTime(); fs_.info == nil || !m.Equal(fs_.info.ModTime()) {
		if m.After(now) {
			m = now
		}
		fs_.mtime = m
	}
	maxTail := int64(p.cfg.MaxTail)
	if fs_.info == nil && info.Size() > maxTail {
		fs_.off, fs_.skipFirst = info.Size()-maxTail, true
	}
	// A job can append without limit: never read more than the last MaxWindow bytes.
	if info.Size()-fs_.off > p.cfg.MaxWindow {
		fs_.off, fs_.skipFirst = info.Size()-p.cfg.MaxWindow, true
	}
	fs_.info = info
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
			if p.cfg.Ledger != nil {
				p.cfg.Ledger.Add(jobID, line, isMain)
			}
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
	if ts.After(now) {
		ts = now // the job writes the time: the future must not postpone a stall
	}
	conv := e.Type == "user" || e.Type == "assistant"
	if !conv {
		return
	}
	if !e.isAgentOutput() {
		f.inert = true
	} else if hasTS && ts.After(f.lastProg) {
		f.lastProg = ts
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
			f.limit, f.limitAt = true, ts
			f.resetAt = time.Time{}
			if t, ok := e.resetsAt(); ok {
				f.resetAt = t
			} else if t, ok := parseResetText(text, ts); ok {
				f.resetAt = t
			}
			// A job can write this entry itself: never trust a reset further out
			// than MaxTranscriptReset (ADR-0014 §5).
			if c := now.Add(MaxTranscriptReset); f.resetAt.After(c) {
				f.resetAt = c
			}
			return
		}
		if e.Message != nil && e.Message.Model != "<synthetic>" {
			f.limit, f.resetAt = false, time.Time{}
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID != "" {
				if len(f.pending) < maxPending { // a job could open calls without end
					f.pending[b.ID] = ts
				}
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
func (p *Probe) readToolUseID(path string) string {
	b, err := readUntrustedFile(func() (*os.File, os.FileInfo, error) { return p.open(path) }, maxMetaBytes)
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
		out = append(out, SubagentEnd{AgentID: id, ToolUseID: p.readToolUseID(filepath.Join(js.subDir, "agent-"+id+".meta.json")), Reason: "usage_limit"})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].AgentID < out[k].AgentID })
	return out
}
