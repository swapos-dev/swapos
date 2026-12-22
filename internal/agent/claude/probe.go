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
	// TickBudget is the most transcript bytes read for one job in one Observe,
	// main file and sub-agent files together (SWAPOS-83): a job with a huge
	// backlog cannot hold the supervisor tick. What is left is read on the next
	// tick, where each file stopped. Default DefaultTickBudget (8 MiB).
	TickBudget int64
	// OnDegraded, when set, is told once per job and reason that the probe gave up
	// part of its view of that job because the job's transcript exceeded a bound
	// (Probe.Degraded lists them). The job is not failed for it.
	OnDegraded func(jobID, reason string)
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
	if cfg.TickBudget <= 0 {
		cfg.TickBudget = DefaultTickBudget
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
	// agents maps the sub-agent files seen in the directory to the parent's
	// tool_use id from their meta file (see followSubagents).
	agents map[string]*agentInfo
	// degraded holds the reasons the probe's view of this job is partial.
	degraded map[string]bool
	// tick counts the directory scans of followSubagents.
	tick uint64
}

// agentInfo is what is known of one agent-<id>.jsonl: the Task tool_use id of the
// parent that started it, once its meta file was read, and how often that failed.
type agentInfo struct {
	toolUseID string
	tries     int
	// sig is the size and mtime seen at the last scan; idle counts the ticks it did
	// not change, lastActive is the tick it last did.
	sig        agentSig
	sigSet     bool
	idle       int
	lastActive uint64
	// parked: the file was let go (quiet, answered or evicted) and is not followed
	// again until its size or mtime differs from parkedSig.
	parked    bool
	parkedSig agentSig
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
	pending   map[string]time.Time // tool_use id -> timestamp, no result yet (main file only)
	// tasks holds the ids of the main file's Task (sub-agent) tool calls with the
	// time they were made; followSubagents maps them to agent files.
	tasks     map[string]time.Time
	dropped   bool  // a tool_use id was not kept (cap or length): the probe is degraded
	parked    bool  // a sub-agent file that is not read now; its state is kept
	behind    bool  // the tick budget ran out with bytes left to read
	skipped   bool  // bytes older than MaxWindow were skipped unread
	ctxTokens int64 // latest main-chain usage seen (main file only)
	ctxModel  string
	ctxTried  bool // ContextUsage fallback already ran for this file
}

func newFileState() *fileState {
	return &fileState{pending: map[string]time.Time{}, tasks: map[string]time.Time{}}
}

func (p *Probe) state(id string) *jobState {
	p.mu.Lock()
	defer p.mu.Unlock()
	js := p.jobs[id]
	if js == nil {
		js = &jobState{files: map[string]*fileState{}, agents: map[string]*agentInfo{}, degraded: map[string]bool{}}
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
	// One budget for the job's transcripts per tick (SWAPOS-83): the main file may
	// use three quarters of it, so that sub-agent files are never starved, and what
	// it leaves goes on to them. Unread bytes wait for the next tick.
	budget := p.cfg.TickBudget
	mainBudget := budget - budget/4
	left := mainBudget
	if err := p.read(j.ID, main, path, true, now, &left); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return obs, nil
		}
		return obs, err
	}
	subBudget := budget - (mainBudget - left)
	for _, n := range p.followSubagents(js, main) {
		// followSubagents returns at most maxSubagentFiles names, and forgets the state
		// of files that are gone, so js.files stays bounded by the directory scan.
		sp := filepath.Join(js.subDir, n)
		f := js.files[sp]
		created := f == nil
		if created {
			f = newFileState()
		}
		// A sub-agent file vanishing is not an error; and a file that cannot be opened
		// (a FIFO, a link) leaves no entry behind.
		if err := p.read(j.ID, f, sp, false, now, &subBudget); err == nil && created {
			js.files[sp] = f
		}
	}
	if main.dropped {
		p.markDegraded(j.ID, js, "tool calls over the tracking bounds: the tool timeout may be late")
	}
	for _, f := range js.files {
		if f.behind && !f.parked {
			p.markDegraded(j.ID, js, "transcript backlog left after the per-tick read budget: detection may lag")
		}
		if f.skipped {
			p.markDegraded(j.ID, js, "transcript bytes older than the read window were skipped unread")
		}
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

// markDegraded records, once per job and reason, that the probe's view of the job
// is partial, and tells OnDegraded.
func (p *Probe) markDegraded(jobID string, js *jobState, reason string) {
	if js.degraded[reason] {
		return
	}
	js.degraded[reason] = true
	if p.cfg.OnDegraded != nil {
		p.cfg.OnDegraded(jobID, reason)
	}
}

// Degraded lists why the probe's view of the job is partial: a bound on what a
// job's transcript can make the probe keep was hit. It is empty for a healthy job.
func (p *Probe) Degraded(jobID string) []string {
	p.mu.Lock()
	js := p.jobs[jobID]
	p.mu.Unlock()
	if js == nil {
		return nil
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	out := make([]string, 0, len(js.degraded))
	for r := range js.degraded {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// subagentNames lists agent-*.jsonl regular files of the job's sub-agent
// directory. The directory is job-writable: it is opened without following
// symlinks, read in batches, and at most maxSubagentScan entries are examined
// and maxSubagentIndex names returned. Entries that are not regular files
// (FIFOs, symlinks, directories) are skipped without being opened.
func (p *Probe) subagentNames(js *jobState) []string {
	names, _ := p.scanSubagents(js)
	return names
}

// scanSubagents is subagentNames that also returns the agent files (by their
// agent-<id>.jsonl name) that have an agent-<id>.meta.json beside them.
func (p *Probe) scanSubagents(js *jobState) (names []string, hasMeta map[string]bool) {
	names, hasMeta, _ = p.scanSubagentsSig(js)
	return names, hasMeta
}

// agentSig is what a directory scan tells of an agent file: if it is the same on
// two ticks, the file was not written in between.
type agentSig struct {
	size  int64
	mtime time.Time
}

func (p *Probe) scanSubagentsSig(js *jobState) (names []string, hasMeta map[string]bool, sigs map[string]agentSig) {
	d, err := openDir(p.cfg.StoreRoot, js.subDir)
	if err != nil {
		return nil, nil, nil
	}
	defer d.Close()
	hasMeta = map[string]bool{}
	sigs = map[string]agentSig{}
	for scanned := 0; scanned < maxSubagentScan && len(names) < maxSubagentIndex; {
		ents, err := d.ReadDir(128)
		for _, de := range ents {
			scanned++
			n := de.Name()
			if !de.Type().IsRegular() || !strings.HasPrefix(n, "agent-") {
				continue
			}
			switch {
			case strings.HasSuffix(n, ".jsonl") && len(names) < maxSubagentIndex:
				names = append(names, n)
				if fi, ierr := de.Info(); ierr == nil {
					sigs[n] = agentSig{fi.Size(), fi.ModTime()}
				}
			case strings.HasSuffix(n, ".meta.json") && len(hasMeta) < maxSubagentIndex:
				hasMeta[strings.TrimSuffix(n, ".meta.json")+".jsonl"] = true
			}
		}
		if err != nil { // io.EOF or a read error: stop either way
			break
		}
	}
	sort.Strings(names)
	return names, hasMeta, sigs
}

// followSubagents picks the sub-agent files to read this tick, at most
// maxSubagentFiles. A job can make a directory far larger than that, so the first
// names in alphabetical order are no choice: the files the probe follows are
//
//  1. those it already follows,
//  2. then those whose meta file (agent-<id>.meta.json, "toolUseId") names a Task
//     tool call of the main transcript, the newest call first: these are the
//     sub-agents the parent is waiting for,
//  3. then the rest, in name order.
//
// Meta files are read maxMetaReads at a time and remembered, so a big directory is
// indexed over a few ticks, not opened every tick.
func (p *Probe) followSubagents(js *jobState, main *fileState) []string {
	names, hasMeta, sigs := p.scanSubagentsSig(js)
	js.tick++
	present := make(map[string]bool, len(names))
	for _, n := range names {
		present[n] = true
	}
	// A file that is gone is forgotten, so a job cannot make entries of files that
	// no longer exist hold the probe's bounds.
	for sp := range js.files {
		if sp != js.path && filepath.Dir(sp) == js.subDir && !present[filepath.Base(sp)] {
			delete(js.files, sp)
		}
	}
	if len(names) == 0 {
		for n := range js.agents {
			delete(js.agents, n)
		}
		return nil
	}
	reads := 0
	for _, n := range names {
		ai := js.agents[n]
		if ai == nil {
			if len(js.agents) >= maxSubagentIndex {
				continue // the index holds the memory a job can make us keep
			}
			ai = &agentInfo{lastActive: js.tick}
			js.agents[n] = ai
		}
		if sg, ok := sigs[n]; ok {
			if !ai.sigSet || sg != ai.sig {
				ai.sig, ai.sigSet, ai.idle, ai.lastActive = sg, true, 0, js.tick
			} else {
				ai.idle++
			}
		}
		if ai.toolUseID == "" && hasMeta[n] && ai.tries < maxMetaTries && reads < maxMetaReads {
			reads++
			ai.tries++
			ai.toolUseID = p.readToolUseID(filepath.Join(js.subDir, strings.TrimSuffix(n, ".jsonl")+".meta.json"))
		}
	}
	for n := range js.agents {
		if !present[n] {
			delete(js.agents, n)
		}
	}
	// pendingTask: the parent still waits for this agent's Task call.
	pendingTask := func(ai *agentInfo) bool {
		if ai == nil || ai.toolUseID == "" {
			return false
		}
		_, open := main.pending[ai.toolUseID]
		return open
	}
	// A parked file is not read, but its state (offset, last progress) is kept, so
	// that it is not read again from the start when it is written, and what it
	// contributed to LastProgress stays.
	park := func(n string, ai *agentInfo) {
		if f := js.files[filepath.Join(js.subDir, n)]; f != nil {
			// Keep only what is needed later (info, off, skipFirst, mtime, lastProg,
			// limit, inert); the id maps go, and start empty again if the file is
			// followed again.
			f.parked = true
			f.pending, f.tasks = nil, nil
		}
		if ai != nil {
			ai.parked, ai.parkedSig = true, ai.sig
		}
	}
	followed := func(n string) bool {
		f := js.files[filepath.Join(js.subDir, n)]
		return f != nil && !f.parked
	}
	var cand, others []string
	for _, n := range names {
		ai := js.agents[n]
		f := js.files[filepath.Join(js.subDir, n)]
		switch {
		case ai == nil:
			others = append(others, n)
		case pendingTask(ai):
			ai.parked = false
			cand = append(cand, n)
		case ai.parked && ai.sigSet && ai.sig == ai.parkedSig:
			// dropped earlier and not written since: not followed again
		case ai.toolUseID != "" && !main.tasks[ai.toolUseID].IsZero(),
			f != nil && ai.idle >= idleDropTicks && !f.limit:
			// its Task call is answered, or it was quiet for idleDropTicks ticks: let
			// it go (an idle file that ended on a limit stays until the cap needs the room)
			park(n, ai)
		default:
			ai.parked = false
			others = append(others, n)
		}
	}
	// More active first; on a tie a file already followed wins.
	byActivity := func(list []string) {
		sort.SliceStable(list, func(i, k int) bool {
			a, b := js.agents[list[i]], js.agents[list[k]]
			if a == nil || b == nil {
				return a != nil
			}
			if a.lastActive != b.lastActive {
				return a.lastActive > b.lastActive
			}
			return followed(list[i]) && !followed(list[k])
		})
	}
	// At most maxAgentsPerTask files per Task call: meta files are job-written, and
	// forged ones naming a real call must not push the real agent out.
	byActivity(cand)
	var mapped []string
	perTask := map[string]int{}
	for _, n := range cand {
		id := js.agents[n].toolUseID
		if perTask[id] >= maxAgentsPerTask {
			others = append(others, n)
			continue
		}
		perTask[id]++
		mapped = append(mapped, n)
	}
	sort.SliceStable(mapped, func(i, k int) bool {
		return main.tasks[js.agents[mapped[i]].toolUseID].After(main.tasks[js.agents[mapped[k]].toolUseID])
	})
	// The rest: the most recently active first, so a new agent file wins over a
	// pre-filled or finished one when the cap is reached.
	byActivity(others)
	out := append(mapped, others...)
	if len(out) > maxSubagentFiles {
		for _, n := range out[maxSubagentFiles:] { // evicted: the least recently active
			park(n, js.agents[n])
		}
		out = out[:maxSubagentFiles]
	}
	for _, n := range out {
		if f := js.files[filepath.Join(js.subDir, n)]; f != nil {
			f.parked = false
			if f.pending == nil {
				f.pending, f.tasks = map[string]time.Time{}, map[string]time.Time{}
			}
		}
	}
	js.capParked()
	return out
}

// capParked keeps at most maxParkedFiles parked entries: past that the least
// recently active are forgotten (they start from the tail if followed again).
func (js *jobState) capParked() {
	var parked []string
	for sp, f := range js.files {
		if f.parked && sp != js.path {
			parked = append(parked, sp)
		}
	}
	if len(parked) <= maxParkedFiles {
		return
	}
	active := func(sp string) uint64 {
		if ai := js.agents[filepath.Base(sp)]; ai != nil {
			return ai.lastActive
		}
		return 0
	}
	sort.Slice(parked, func(i, k int) bool {
		if ai, ak := active(parked[i]), active(parked[k]); ai != ak {
			return ai < ak
		}
		return parked[i] < parked[k]
	})
	for _, sp := range parked[:len(parked)-maxParkedFiles] {
		delete(js.files, sp)
	}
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
//
// budget is the number of bytes this call may still read (shared by the job's
// files for one Observe); it is lowered by what is read. When it is used up the
// call returns and the next one continues at the stored offset. At least one chunk
// is read per call, so a file always makes progress.
func (p *Probe) read(jobID string, fs_ *fileState, path string, isMain bool, now time.Time, budget *int64) error {
	if *budget <= 0 {
		fs_.behind = true // not read at all this tick
		return nil
	}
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
		fs_.skipped = true
	}
	fs_.info = info
	for {
		remaining := info.Size() - fs_.off
		if remaining <= 0 {
			fs_.behind = false
			return nil
		}
		if *budget <= 0 {
			fs_.behind = true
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
		*budget -= int64(n)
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
		if isMain { // only the main file's open calls matter (ToolStartedAt)
			for _, b := range blocks {
				if b.Type == "tool_use" && b.ID != "" {
					f.noteToolUse(&b, ts)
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

// taskTools name the tool calls that start a sub-agent.
var taskTools = map[string]bool{"Task": true, "Agent": true}

// noteToolUse keeps the id of an open tool call, and of a Task call. A job writes
// its own transcript, so the number and the length of ids are bounded: over a
// bound the id is not kept, which is remembered in dropped (the probe is then
// degraded for the job, see Probe.Degraded). The set kept stays bounded, and a
// healthy job never reaches the bounds.
func (f *fileState) noteToolUse(b *block, ts time.Time) {
	if len(b.ID) > maxToolUseIDLen {
		f.dropped = true
		return
	}
	if _, known := f.pending[b.ID]; !known && len(f.pending) >= maxPending {
		f.dropped = true
		return
	}
	f.pending[b.ID] = ts
	if taskTools[b.Name] {
		if _, known := f.tasks[b.ID]; known || len(f.tasks) < maxTasks {
			f.tasks[b.ID] = ts
		} else {
			f.dropped = true
		}
	}
}

// readToolUseID reads the parent's tool_use id from agent-<id>.meta.json. An id
// longer than maxToolUseIDLen is ignored.
func (p *Probe) readToolUseID(path string) string {
	b, err := readUntrustedFile(func() (*os.File, os.FileInfo, error) { return p.open(path) }, maxMetaBytes)
	if err != nil {
		return ""
	}
	var m struct {
		ToolUseID string `json:"toolUseId"`
	}
	_ = json.Unmarshal(b, &m)
	if len(m.ToolUseID) > maxToolUseIDLen {
		return ""
	}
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
		if path == js.path || f.parked || !f.limit || !strings.HasPrefix(base, "agent-") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(base, "agent-"), ".jsonl")
		out = append(out, SubagentEnd{AgentID: id, ToolUseID: p.readToolUseID(filepath.Join(js.subDir, "agent-"+id+".meta.json")), Reason: "usage_limit"})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].AgentID < out[k].AgentID })
	return out
}
