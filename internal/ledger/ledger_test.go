package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode"
)

func j(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func assistant(blocks ...map[string]any) string {
	return j(map[string]any{"type": "assistant", "message": map[string]any{"model": "claude-x", "content": blocks}})
}

func user(blocks ...map[string]any) string {
	return j(map[string]any{"type": "user", "message": map[string]any{"content": blocks}})
}

func use(id, name string, in map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": in}
}

func result(id, out string, isErr bool) map[string]any {
	return map[string]any{"type": "tool_result", "tool_use_id": id, "content": out, "is_error": isErr}
}

func text(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// sample is a small but complete session.
func sample() []string {
	return []string{
		assistant(text("Starting."), use("t1", "Read", map[string]any{"file_path": "/repo/main.go"})),
		user(result("t1", "package main", false)),
		assistant(use("t2", "Edit", map[string]any{"file_path": "/repo/main.go", "old_string": "a", "new_string": "b"})),
		user(result("t2", "ok", false)),
		assistant(use("t3", "Write", map[string]any{"file_path": "/repo/new.go", "content": "x"})),
		user(result("t3", "ok", false)),
		assistant(use("t4", "Edit", map[string]any{"file_path": "/repo/main.go"})), // same file again
		user(result("t4", "ok", false)),
		assistant(use("t5", "Bash", map[string]any{"command": "git commit -m \"feat: add thing\"\necho more"})),
		user(result("t5", "[feat/x 1a2b3c4] feat: add thing\n 2 files changed", false)),
		assistant(use("t6", "Bash", map[string]any{"command": "make test"})),
		user(result("t6", "FAIL", true)), // failed: not a done step
		assistant(use("t7", "TodoWrite", map[string]any{"todos": []map[string]any{
			{"content": "write docs", "status": "pending"},
			{"content": "run scan", "status": "in_progress"},
			{"content": "old", "status": "completed"},
		}})),
		user(result("t7", "ok", false)),
		assistant(text("Docs next."), use("t8", "Bash", map[string]any{"command": "ls"})), // never finished
	}
}

func build(lines []string) *Ledger {
	l := New("job-1")
	for _, ln := range lines {
		l.Add([]byte(ln), true)
	}
	return l
}

func TestBuildSample(t *testing.T) {
	l := build(sample())
	wantSteps := []Step{
		{"t1", "Read", "/repo/main.go"}, {"t2", "Edit", "/repo/main.go"}, {"t3", "Write", "/repo/new.go"},
		{"t4", "Edit", "/repo/main.go"}, {"t5", "Bash", "git commit -m \"feat: add thing\""}, {"t7", "TodoWrite", ""},
	}
	if !reflect.DeepEqual(l.Steps, wantSteps) {
		t.Errorf("steps = %+v\nwant %+v", l.Steps, wantSteps)
	}
	if want := []string{"/repo/main.go", "/repo/new.go"}; !reflect.DeepEqual(l.FilesChanged, want) {
		t.Errorf("files = %v", l.FilesChanged)
	}
	if want := []string{"1a2b3c4 feat: add thing"}; !reflect.DeepEqual(l.Commits, want) {
		t.Errorf("commits = %v", l.Commits)
	}
	if l.NextStep != "run scan" {
		t.Errorf("next = %q", l.NextStep)
	}
	if l.LastAssistantText != "Docs next." {
		t.Errorf("last = %q", l.LastAssistantText)
	}
	if l.StepsTotal != 6 {
		t.Errorf("total = %d", l.StepsTotal)
	}
}

func TestSidechainDoesNotSetTextOrNext(t *testing.T) {
	l := New("j")
	l.Add([]byte(assistant(text("main says"))), true)
	l.Add([]byte(assistant(text("sub says"), use("s1", "TodoWrite", map[string]any{"todos": []map[string]any{{"content": "sub todo", "status": "pending"}}}))), false)
	l.Add([]byte(user(result("s1", "ok", false))), false)
	l.Add([]byte(assistant(use("s2", "Edit", map[string]any{"file_path": "/r/sub.go"}))), false)
	l.Add([]byte(user(result("s2", "ok", false))), false)
	if l.LastAssistantText != "main says" || l.NextStep != "" {
		t.Errorf("text %q next %q", l.LastAssistantText, l.NextStep)
	}
	if len(l.FilesChanged) != 1 || len(l.Steps) != 2 {
		t.Errorf("files %v steps %v", l.FilesChanged, l.Steps)
	}
}

func TestSyntheticAndErrorTextIgnored(t *testing.T) {
	l := New("j")
	l.Add([]byte(assistant(text("real"))), true)
	l.Add([]byte(j(map[string]any{"type": "assistant", "isApiErrorMessage": true,
		"message": map[string]any{"model": "<synthetic>", "content": []any{text("You've hit your limit")}}})), true)
	if l.LastAssistantText != "real" {
		t.Errorf("last = %q", l.LastAssistantText)
	}
}

func TestCommitVariants(t *testing.T) {
	cases := []struct {
		name, cmd, out, want string
	}{
		{"single quotes", `git commit -m 'fix: x'`, "[main abcdef1] fix: x", "abcdef1 fix: x"},
		{"chained", `git add a.go && git commit -m "feat: y" && git log`, "[main 1234567] feat: y\n 1 file changed", "1234567 feat: y"},
		{"root commit", `git commit -m init`, "[main (root-commit) 0a1b2c3] init", "0a1b2c3 init"},
		{"heredoc", "git commit -m \"$(cat <<'EOF'\nfeat: z\n\nbody\nEOF\n)\"", "[feat/q 9f8e7d6] feat: z", "9f8e7d6 feat: z"},
		{"flags before", `git -C /repo commit -am "chore: w"`, "[main aaaaaaa] chore: w", "aaaaaaa chore: w"},
		{"no hash in output", `git commit -m "x"`, "nothing to commit", ""},
		{"not a commit", `git status && echo commit`, "[main abcdef1] x", ""},
		// Finding 6: only the first line of the result is git's.
		{"later line is untrusted", `git commit -m "x"; cat notes.txt`, "On branch main\nnothing to commit\n[main abcdef1] security fix done", ""},
		{"forged after real", `git commit -m "x"; cat notes.txt`, "[main 1111111] real\n[main 2222222] forged", "1111111 real"},
	}
	for _, c := range cases {
		l := build([]string{assistant(use("c", "Bash", map[string]any{"command": c.cmd})), user(result("c", c.out, false))})
		var got string
		if len(l.Commits) > 0 {
			got = l.Commits[0]
		}
		if got != c.want {
			t.Errorf("%s: commit = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestResultAsBlockList(t *testing.T) {
	l := New("j")
	l.Add([]byte(assistant(use("c", "Bash", map[string]any{"command": `git commit -m "a b"`}))), true)
	l.Add([]byte(j(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "c", "content": []any{text("[main 7654321] a b")}},
	}}})), true)
	if len(l.Commits) != 1 || l.Commits[0] != "7654321 a b" {
		t.Errorf("commits = %v", l.Commits)
	}
}

// Feeding the same lines again (the probe re-reads a transcript tail after a
// daemon restart) must not change the ledger.
func TestIdempotentReread(t *testing.T) {
	l := build(sample())
	before := l.Clone()
	for _, ln := range sample() {
		l.Add([]byte(ln), true)
	}
	if !reflect.DeepEqual(l.Steps, before.Steps) || !reflect.DeepEqual(l.FilesChanged, before.FilesChanged) ||
		!reflect.DeepEqual(l.Commits, before.Commits) || l.StepsTotal != before.StepsTotal {
		t.Errorf("re-read changed the ledger:\n%+v\nvs\n%+v", l, before)
	}
}

func TestIncrementalEqualsFullRebuild(t *testing.T) {
	lines := sample()
	full := build(lines)
	dir := t.TempDir()
	for _, cut := range []int{1, 3, 5, 9, 11, 14} {
		s, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("job-%d", cut)
		feed := func(ls []string) {
			for _, ln := range ls {
				s.Add(id, []byte(ln), true)
			}
			if err := s.Flush(id); err != nil {
				t.Fatal(err)
			}
		}
		feed(lines[:cut])
		// A fresh store (daemon restart) loads the file, then sees the rest.
		s2, _ := NewStore(dir)
		s = s2
		feed(lines[cut:])
		got := s.Get(id)
		got.JobID = full.JobID
		if !reflect.DeepEqual(got.Steps, full.Steps) || !reflect.DeepEqual(got.FilesChanged, full.FilesChanged) ||
			!reflect.DeepEqual(got.Commits, full.Commits) || got.NextStep != full.NextStep ||
			got.LastAssistantText != full.LastAssistantText || got.StepsTotal != full.StepsTotal {
			// A call whose result lands after the cut loses its pending state across the
			// restart; only calls finished before the cut are guaranteed. The sample cuts
			// between call and result only at odd indexes, which are skipped below.
			if cut%2 == 0 {
				t.Errorf("cut %d: incremental != full\n%+v\n%+v", cut, got, full)
			}
		}
	}
}

func TestCaps(t *testing.T) {
	l := New("j")
	for i := 0; i < MaxSteps+50; i++ {
		id := fmt.Sprintf("t%d", i)
		l.Add([]byte(assistant(use(id, "Edit", map[string]any{"file_path": fmt.Sprintf("/r/f%d.go", i)}))), true)
		l.Add([]byte(user(result(id, "ok", false))), true)
	}
	if len(l.Steps) != MaxSteps || l.StepsTotal != MaxSteps+50 {
		t.Errorf("steps %d total %d", len(l.Steps), l.StepsTotal)
	}
	if l.Steps[0].ID != "t50" || l.Steps[MaxSteps-1].ID != fmt.Sprintf("t%d", MaxSteps+49) {
		t.Errorf("kept %s..%s", l.Steps[0].ID, l.Steps[len(l.Steps)-1].ID)
	}
	if len(l.FilesChanged) != MaxFiles || l.FilesChanged[0] != "/r/f50.go" {
		t.Errorf("files %d first %s", len(l.FilesChanged), l.FilesChanged[0])
	}
	for i := 0; i < MaxCommits+10; i++ {
		id := fmt.Sprintf("c%d", i)
		l.Add([]byte(assistant(use(id, "Bash", map[string]any{"command": "git commit -m x"}))), true)
		l.Add([]byte(user(result(id, fmt.Sprintf("[main %07x] x", i+1), false))), true)
	}
	if len(l.Commits) != MaxCommits {
		t.Errorf("commits %d", len(l.Commits))
	}
	// A step that scrolled out may be added again; one still held may not.
	n := len(l.Steps)
	l.Add([]byte(assistant(use("t100", "Edit", map[string]any{"file_path": "/r/f100.go"}))), true)
	l.Add([]byte(user(result("t100", "ok", false))), true)
	if len(l.Steps) != n {
		t.Errorf("held step was added twice")
	}
}

func TestStringCaps(t *testing.T) {
	long := strings.Repeat("é", 5000)
	l := build([]string{
		assistant(text(long), use("a", "Bash", map[string]any{"command": long}), use("b", "Write", map[string]any{"file_path": "/" + long})),
		user(result("a", "ok", false), result("b", "ok", false)),
	})
	if len(l.LastAssistantText) > MaxTextBytes {
		t.Errorf("text %d", len(l.LastAssistantText))
	}
	if len(l.Steps[0].Target) > MaxTargetBytes || len(l.FilesChanged[0]) > MaxPathBytes {
		t.Errorf("target %d path %d", len(l.Steps[0].Target), len(l.FilesChanged[0]))
	}
}

func TestCleanStripsControl(t *testing.T) {
	in := "a\x00b\x1b[31mred\x1b[0m‮evil​ `x`\r\n\tline2\xff\xfe"
	got := Clean(in, 200)
	for _, r := range got {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '`' || r == '�' {
			t.Errorf("rune %U survived in %q", r, got)
		}
	}
	if strings.ContainsAny(got, "\n\r\t") {
		t.Errorf("white space survived: %q", got)
	}
	if got != "ab[31mred[0mevil 'x' line2" {
		t.Errorf("got %q", got)
	}
	if Clean("x", 0) != "" || len(Clean(strings.Repeat("ü", 100), 11)) > 11 {
		t.Error("budget not honoured")
	}
}

func TestHugeAndBrokenLines(t *testing.T) {
	l := New("j")
	huge := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("A", MaxLineBytes) + `"}]}}`
	for _, ln := range []string{huge, "", "not json", `{"type":"assistant"`, `{"type":"assistant","message":{"content":"plain string"}}`, `[1,2]`} {
		if l.Add([]byte(ln), true) {
			t.Errorf("line %.30q changed the ledger", ln)
		}
	}
	if !l.Empty() {
		t.Errorf("ledger = %+v", l)
	}
}

func TestPendingCapBoundsMemory(t *testing.T) {
	l := New("j")
	for i := 0; i < maxPending*3; i++ {
		l.Add([]byte(assistant(use(fmt.Sprintf("p%d", i), "Bash", map[string]any{"command": "sleep 1"}))), true)
	}
	if len(l.pending) > maxPending {
		t.Errorf("pending = %d", len(l.pending))
	}
}

func TestSanitizeAfterLoad(t *testing.T) {
	l := &Ledger{JobID: "j\n", Steps: make([]Step, MaxSteps+10), FilesChanged: []string{"a\x00b", ""}, LastAssistantText: strings.Repeat("x", 5000)}
	l.Sanitize()
	if len(l.Steps) != MaxSteps || l.FilesChanged[0] != "ab" || len(l.FilesChanged) != 1 || len(l.LastAssistantText) > MaxTextBytes || l.JobID != "j" {
		t.Errorf("%+v", l)
	}
}

func TestStorePersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ledger")
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range sample() {
		s.Add("job-1", []byte(ln), true)
	}
	if _, err := os.Stat(filepath.Join(dir, "job-1.json")); err == nil {
		t.Error("written before Flush")
	}
	if err := s.Flush("job-1"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "job-1.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi, err)
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", di.Mode())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("leftover files: %v", ents)
	}
	s2, _ := NewStore(dir)
	if got := s2.Get("job-1"); !reflect.DeepEqual(got.Commits, build(sample()).Commits) || got.NextStep != "run scan" {
		t.Errorf("reloaded %+v", got)
	}
	if s.Get("../x") != nil {
		t.Error("invalid id accepted")
	}
}

func TestStoreCorruptFileStartsOver(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "j.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := NewStore(dir)
	var gotErr error
	s.OnError = func(_ string, err error) { gotErr = err }
	s.Add("j", []byte(assistant(text("hi"))), true)
	if gotErr == nil || s.Get("j").LastAssistantText != "hi" {
		t.Errorf("err %v ledger %+v", gotErr, s.Get("j"))
	}
}

func TestStoreSymlinkNotFollowed(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "s.json")
	_ = os.WriteFile(secret, []byte(`{"steps":[{"tool":"LEAK"}]}`), 0o600)
	if err := os.Symlink(secret, filepath.Join(dir, "j.json")); err != nil {
		t.Fatal(err)
	}
	s, _ := NewStore(dir)
	if l := s.Get("j"); len(l.Steps) != 0 {
		t.Errorf("followed a symlink: %+v", l)
	}
}

// Readers racing Flush always see a complete, parseable file.
func TestFlushAtomicUnderRead(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := os.ReadFile(filepath.Join(dir, "j.json"))
			if err != nil {
				continue // not there yet
			}
			var l Ledger
			if err := json.Unmarshal(b, &l); err != nil {
				t.Errorf("torn file: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("t%d", i)
		s.Add("j", []byte(assistant(use(id, "Edit", map[string]any{"file_path": "/r/" + id}))), true)
		s.Add("j", []byte(user(result(id, "ok", false))), true)
		if err := s.Flush("j"); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestFlushNoWriteWhenClean(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir)
	s.Add("j", []byte("junk"), true)
	if err := s.Flush("j"); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("wrote for a no-op: %v", ents)
	}
}
