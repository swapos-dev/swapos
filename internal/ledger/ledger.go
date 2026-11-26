// Package ledger keeps the task ledger of a job: what the agent has done so far,
// built by the daemon from the job's own transcript (ARCHITECTURE §6.2, SWAPOS-23).
//
// The transcript is written by the job, so everything in it is untrusted data
// (ADR-0014): lines are size-capped before they are parsed, every string that
// enters the ledger is stripped of control characters and length-capped, and the
// ledger only ever feeds the same job's continuation prompt (as quoted data, see
// Continuation) and `swapos job show`. It never decides anything.
package ledger

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Caps. The ledger lives in memory and on disk per job; none of them can be
// raised by what a transcript contains.
const (
	MaxSteps        = 500
	MaxFiles        = 500
	MaxCommits      = 100
	MaxTargetBytes  = 120
	MaxToolBytes    = 40
	MaxPathBytes    = 256
	MaxCommitBytes  = 160
	MaxTextBytes    = 1 << 10
	MaxNextBytes    = 200
	MaxLineBytes    = 1 << 20 // longer transcript lines are skipped unparsed
	maxPending      = 512
	maxIDBytes      = 80
	maxResultBytes  = 64 << 10 // only the head of a tool result is searched for a hash
	maxCommandBytes = 8 << 10
)

// Step is one finished tool call.
type Step struct {
	ID     string `json:"id,omitempty"` // tool_use id; makes re-reading a transcript idempotent
	Tool   string `json:"tool"`
	Target string `json:"target,omitempty"`
}

// Ledger is the state of one job's task as far as its transcript shows.
type Ledger struct {
	JobID             string   `json:"job_id,omitempty"`
	Steps             []Step   `json:"steps"`
	FilesChanged      []string `json:"files_changed"`
	Commits           []string `json:"commits"`
	LastAssistantText string   `json:"last_assistant_text,omitempty"`
	NextStep          string   `json:"next_step,omitempty"`

	// StepsTotal counts every finished call ever added, including those that
	// scrolled out of Steps.
	StepsTotal int `json:"steps_total"`

	pending   map[string]pendingCall
	pendOrder []string        // ids in the order they were opened, for eviction
	seen      map[string]bool // ids of Steps, rebuilt lazily
	fileSet   map[string]bool
	comSet    map[string]bool
}

type pendingCall struct {
	step    Step
	file    string
	commit  string // subject from `git commit -m`, "" when the call is no commit
	isBash  bool
	hasCmit bool
}

// New returns an empty ledger for a job.
func New(jobID string) *Ledger { return &Ledger{JobID: Clean(jobID, maxIDBytes)} }

// Empty reports whether the ledger holds nothing worth a prompt.
func (l *Ledger) Empty() bool {
	return l == nil || (len(l.Steps) == 0 && len(l.FilesChanged) == 0 && len(l.Commits) == 0 &&
		l.NextStep == "" && l.LastAssistantText == "")
}

// Clone returns a deep copy (without the transient parse state).
func (l *Ledger) Clone() *Ledger {
	c := &Ledger{JobID: l.JobID, LastAssistantText: l.LastAssistantText, NextStep: l.NextStep, StepsTotal: l.StepsTotal}
	c.Steps = append([]Step(nil), l.Steps...)
	c.FilesChanged = append([]string(nil), l.FilesChanged...)
	c.Commits = append([]string(nil), l.Commits...)
	return c
}

// Sanitize makes a ledger read from disk obey every cap again: the file is only
// root-writable, but a bug or a downgrade must not turn into an oversized prompt.
func (l *Ledger) Sanitize() {
	l.JobID = Clean(l.JobID, maxIDBytes)
	steps := l.Steps[:0:0]
	for _, s := range l.Steps {
		steps = append(steps, Step{ID: Clean(s.ID, maxIDBytes), Tool: Clean(s.Tool, MaxToolBytes), Target: Clean(s.Target, MaxTargetBytes)})
	}
	if len(steps) > MaxSteps {
		steps = steps[len(steps)-MaxSteps:]
	}
	l.Steps = steps
	l.FilesChanged = cleanList(l.FilesChanged, MaxPathBytes, MaxFiles)
	l.Commits = cleanList(l.Commits, MaxCommitBytes, MaxCommits)
	l.LastAssistantText = Clean(l.LastAssistantText, MaxTextBytes)
	l.NextStep = Clean(l.NextStep, MaxNextBytes)
	if l.StepsTotal < len(l.Steps) {
		l.StepsTotal = len(l.Steps)
	}
	l.seen, l.fileSet, l.comSet = nil, nil, nil
}

func cleanList(in []string, n, max int) []string {
	out := make([]string, 0, min(len(in), max))
	for _, s := range in {
		if s = Clean(s, n); s != "" {
			out = append(out, s)
		}
	}
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

// Clean turns untrusted text into one safe line of at most n bytes: invalid
// UTF-8, control and format characters (newlines, escapes, bidi overrides) are
// dropped or become one space, backticks become quotes (they could close the
// fence the ledger is shown in), runs of white space collapse.
func Clean(s string, n int) string {
	if n <= 0 {
		return ""
	}
	// Bound the work first: a line of a megabyte is never worth scanning whole.
	if len(s) > 4*n+16 {
		s = s[:4*n+16]
	}
	var b strings.Builder
	space := false
	tildes := 0
	for _, r := range s {
		switch {
		case r == utf8.RuneError:
			continue
		case unicode.IsSpace(r) || r == '\n' || r == '\r' || r == '\t':
			space = true
			continue
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Co, r):
			continue
		case r == '`' || r == '｀' || r == 'ˋ' || r == '`' || r == '‵':
			r = '\'' // the grave accent and its look-alikes (fullwidth, modifier, Greek varia, reversed prime)
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
			tildes = 0
		}
		space = false
		// A run of three tildes would look like a fence: keep at most two. Only
		// emitted runes count, so a dropped rune cannot split a run.
		if r != '~' {
			tildes = 0
		} else if tildes++; tildes > 2 {
			continue
		}
		b.WriteRune(r)
	}
	return clip(b.String(), n)
}

// clip cuts s to at most n bytes on a rune boundary, appending "…" inside the budget.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ell = "…"
	cut := max(0, n-len(ell))
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ell
}

// entry is the subset of a transcript line the ledger reads.
type entry struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	IsAPIError  bool   `json:"isApiErrorMessage"`
	Message     *struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// Add folds one transcript line into the ledger and reports whether it changed.
// main is true for the job's own transcript and false for a sub-agent's: sub-agent
// calls count as steps and files, but not as the job's last message or next step.
// Lines that are too long or not JSON are ignored.
func (l *Ledger) Add(line []byte, main bool) bool {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || len(line) > MaxLineBytes {
		return false
	}
	var e entry
	if err := json.Unmarshal(line, &e); err != nil && !isTypeErr(err) {
		return false
	}
	if e.Message == nil || (e.Type != "assistant" && e.Type != "user") {
		return false
	}
	raw := bytes.TrimSpace(e.Message.Content)
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var bs []block
	_ = json.Unmarshal(raw, &bs) // partial results are fine
	changed := false
	if e.Type == "assistant" {
		var text strings.Builder
		for _, b := range bs {
			switch b.Type {
			case "text":
				text.WriteString(b.Text)
				text.WriteByte('\n')
			case "tool_use":
				changed = l.toolUse(b, main) || changed
			}
		}
		if main && !e.IsSidechain && !e.IsAPIError && e.Message.Model != "<synthetic>" {
			if t := Clean(text.String(), MaxTextBytes); t != "" && t != l.LastAssistantText {
				l.LastAssistantText, changed = t, true
			}
		}
		return changed
	}
	for _, b := range bs {
		if b.Type == "tool_result" {
			changed = l.toolResult(b) || changed
		}
	}
	return changed
}

func isTypeErr(err error) bool {
	_, ok := err.(*json.UnmarshalTypeError)
	return ok
}

// summarizeKeys are the input fields that name what a call acted on, in order.
var summarizeKeys = []string{"file_path", "notebook_path", "path", "command", "pattern", "url", "query", "description", "prompt"}

func (l *Ledger) toolUse(b block, main bool) bool {
	id := Clean(b.ID, maxIDBytes)
	tool := Clean(b.Name, MaxToolBytes)
	if id == "" || tool == "" {
		return false
	}
	var in map[string]json.RawMessage
	_ = json.Unmarshal(b.Input, &in)
	str := func(k string) string {
		var s string
		if v, ok := in[k]; ok && json.Unmarshal(v, &s) == nil {
			return s
		}
		return ""
	}
	pc := pendingCall{step: Step{ID: id, Tool: tool}}
	for _, k := range summarizeKeys {
		if s := str(k); s != "" {
			pc.step.Target = Clean(firstLine(s, maxCommandBytes), MaxTargetBytes)
			break
		}
	}
	changed := false
	switch tool {
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		p := str("file_path")
		if p == "" {
			p = str("notebook_path")
		}
		pc.file = Clean(p, MaxPathBytes)
	case "Bash":
		pc.isBash = true
		if subj, ok := commitSubject(str("command")); ok {
			pc.hasCmit, pc.commit = true, subj
		}
	case "TodoWrite":
		if main {
			var td struct {
				Todos []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"todos"`
			}
			if json.Unmarshal(b.Input, &td) == nil {
				next := ""
				for _, want := range []string{"in_progress", "pending"} {
					for _, t := range td.Todos {
						if t.Status == want && next == "" {
							next = Clean(t.Content, MaxNextBytes)
						}
					}
				}
				if next != l.NextStep {
					l.NextStep, changed = next, true
				}
			}
		}
	}
	if l.pending == nil {
		l.pending = map[string]pendingCall{}
	}
	if _, dup := l.pending[id]; !dup {
		if len(l.pending) >= maxPending {
			l.evictPending() // the oldest unanswered call makes room: new calls must still count
		}
		l.pendOrder = append(l.pendOrder, id)
	}
	l.pending[id] = pc
	// Answered ids stay in the order list until it is compacted; a job that
	// answers all its calls must not grow it either.
	if len(l.pendOrder) > 2*maxPending {
		l.compactOrder()
	}
	return changed
}

// evictPending drops the oldest call that still waits for its result.
func (l *Ledger) evictPending() {
	for len(l.pendOrder) > 0 {
		k := l.pendOrder[0]
		l.pendOrder = l.pendOrder[1:]
		if _, ok := l.pending[k]; ok {
			delete(l.pending, k)
			return
		}
	}
}

// compactOrder keeps only the ids still waiting for a result, each once (at its
// newest opening: an id may be reused after its answer), so at most maxPending.
func (l *Ledger) compactOrder() {
	seen := make(map[string]bool, len(l.pending))
	live := make([]string, 0, len(l.pending))
	for i := len(l.pendOrder) - 1; i >= 0; i-- {
		k := l.pendOrder[i]
		if _, ok := l.pending[k]; ok && !seen[k] {
			seen[k] = true
			live = append(live, k)
		}
	}
	slices.Reverse(live)
	l.pendOrder = live
}

func (l *Ledger) toolResult(b block) bool {
	id := Clean(b.ToolUseID, maxIDBytes)
	pc, ok := l.pending[id]
	if !ok {
		return false
	}
	delete(l.pending, id)
	if b.IsError {
		return false // a failed call is not a finished step
	}
	l.index()
	if l.seen[pc.step.ID] {
		return false
	}
	changed := l.addStep(pc.step)
	if pc.file != "" {
		changed = l.addFile(pc.file) || changed
	}
	if pc.hasCmit {
		if hash, subj, ok := commitFromResult(resultText(b.Content)); ok {
			if strings.TrimSpace(subj) == "" {
				subj = pc.commit // git's own line is the better source; the command is the fallback
			}
			changed = l.addCommit(Clean(hash+" "+subj, MaxCommitBytes)) || changed
		}
	}
	return changed
}

// index rebuilds the dedupe sets after a Sanitize or a load from disk.
func (l *Ledger) index() {
	if l.seen != nil {
		return
	}
	l.seen, l.fileSet, l.comSet = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range l.Steps {
		if s.ID != "" {
			l.seen[s.ID] = true
		}
	}
	for _, f := range l.FilesChanged {
		l.fileSet[f] = true
	}
	for _, c := range l.Commits {
		l.comSet[c] = true
	}
}

func (l *Ledger) addStep(s Step) bool {
	l.Steps = append(l.Steps, s)
	l.seen[s.ID] = true
	l.StepsTotal++
	if len(l.Steps) > MaxSteps {
		drop := len(l.Steps) - MaxSteps
		for _, d := range l.Steps[:drop] {
			delete(l.seen, d.ID)
		}
		l.Steps = append([]Step(nil), l.Steps[drop:]...)
	}
	return true
}

func (l *Ledger) addFile(p string) bool {
	if l.fileSet[p] {
		return false
	}
	l.fileSet[p] = true
	l.FilesChanged = append(l.FilesChanged, p)
	if len(l.FilesChanged) > MaxFiles {
		delete(l.fileSet, l.FilesChanged[0])
		l.FilesChanged = append([]string(nil), l.FilesChanged[1:]...)
	}
	return true
}

func (l *Ledger) addCommit(c string) bool {
	if c == "" || l.comSet[c] {
		return false
	}
	l.comSet[c] = true
	l.Commits = append(l.Commits, c)
	if len(l.Commits) > MaxCommits {
		delete(l.comSet, l.Commits[0])
		l.Commits = append([]string(nil), l.Commits[1:]...)
	}
	return true
}

func firstLine(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return s
}

// resultText returns the text of a tool_result's content (a string or a list of
// text blocks), at most maxResultBytes of it.
func resultText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var s string
	if raw[0] == '"' {
		_ = json.Unmarshal(raw, &s)
	} else {
		var bs []block
		_ = json.Unmarshal(raw, &bs)
		var sb strings.Builder
		for _, b := range bs {
			if b.Type == "text" {
				sb.WriteString(b.Text)
				sb.WriteByte('\n')
			}
		}
		s = sb.String()
	}
	if len(s) > maxResultBytes {
		s = s[:maxResultBytes]
	}
	return s
}

var (
	commitCmdRe = regexp.MustCompile(`(?:^|[;&|(\s])git\s+(?:-[^\s]+\s+(?:[^\s-][^\s]*\s+)?)*commit\b`)
	// -m "subject", -m 'subject', -m subject, --message=...; heredoc forms give no subject.
	subjectRe = regexp.MustCompile(`(?:\s-[a-zA-Z]*m|\s--message)[\s=]*(?:"((?:[^"\\]|\\.)*)"|'([^']*)'|([^\s"'<$][^\s]*))`)
	// "[branch abc1234] subject" and "[branch (root-commit) abc1234] subject"
	// Only the first line of the output counts (git prints it first): a later line
	// of the same result may be anything the command printed.
	commitOutRe = regexp.MustCompile(`^\[[^\]\s]+(?: \(root-commit\))? ([0-9a-f]{7,12})\] (.*)$`)
)

// commitSubject returns the subject of a `git commit -m` command line. ok is
// false when the command is no commit; the subject may be empty (heredoc, editor).
func commitSubject(cmd string) (subject string, ok bool) {
	if len(cmd) > maxCommandBytes {
		cmd = cmd[:maxCommandBytes]
	}
	if !commitCmdRe.MatchString(cmd) {
		return "", false
	}
	if m := subjectRe.FindStringSubmatch(cmd); m != nil {
		subject = m[1] + m[2] + m[3]
		subject = strings.ReplaceAll(subject, `\"`, `"`)
	}
	return Clean(subject, MaxCommitBytes-14), true
}

// commitFromResult finds git's own `[branch hash] subject` line in the output.
func commitFromResult(out string) (hash, subject string, ok bool) {
	first := strings.TrimSpace(out)
	if i := strings.IndexAny(first, "\r\n"); i >= 0 {
		first = first[:i]
	}
	m := commitOutRe.FindStringSubmatch(first)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}
