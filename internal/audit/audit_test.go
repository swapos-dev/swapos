package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var t0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func rec(i int, session, decision string) Record {
	return Record{Time: t0.Add(time.Duration(i) * time.Second), SessionID: session, ToolUseID: fmt.Sprint("t", i),
		Tool: "Bash", Cwd: "/w", Decision: decision, Rules: []Rule{{ID: "r", Decision: decision}}, Summary: "ls"}
}

func TestValidate(t *testing.T) {
	ok := rec(0, "s", Allow)
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	long := func(n int) string { return strings.Repeat("a", n) }
	bad := map[string]func(*Record){
		"decision":   func(r *Record) { r.Decision = "maybe" },
		"empty dec":  func(r *Record) { r.Decision = "" },
		"time":       func(r *Record) { r.Time = time.Time{} },
		"session":    func(r *Record) { r.SessionID = long(257) },
		"tool":       func(r *Record) { r.Tool = long(257) },
		"cwd":        func(r *Record) { r.Cwd = long(4097) },
		"reason":     func(r *Record) { r.Reason = long(4097) },
		"summary":    func(r *Record) { r.Summary = long(516) },
		"rules":      func(r *Record) { r.Rules = make([]Rule, 65) },
		"rule id":    func(r *Record) { r.Rules = []Rule{{ID: long(257)}} },
		"digest":     func(r *Record) { r.InputSHA256 = "xyz" },
		"digest cap": func(r *Record) { r.InputSHA256 = strings.Repeat("A", 64) },
	}
	for name, mut := range bad {
		r := rec(0, "s", Deny)
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	edge := rec(0, "s", Error)
	edge.Summary = long(515)
	edge.Rules = make([]Rule, 64)
	edge.InputSHA256 = Digest(json.RawMessage(`{}`))
	if err := edge.Validate(); err != nil {
		t.Errorf("limits are inclusive: %v", err)
	}
}

func TestSummaryAndTruncate(t *testing.T) {
	cases := []struct{ tool, in, want string }{
		{"Bash", `{"command":"ls -l"}`, "ls -l"},
		{"Read", `{"file_path":"/a/b"}`, "/a/b"},
		{"Write", `{"file_path":"/a/c","content":"SECRET"}`, "/a/c"},
		{"Edit", `{"file_path":"/a/d","old_string":"x"}`, "/a/d"},
		{"WebFetch", `{"url":"https://example.org/x"}`, "https://example.org/x"},
		{"Grep", `{"pattern":"x"}`, ""},
		{"Bash", `{"command":5}`, ""},
		{"Bash", `[1]`, ""},
		{"Bash", ``, ""},
	}
	for _, c := range cases {
		if got := Summary(c.tool, json.RawMessage(c.in)); got != c.want {
			t.Errorf("Summary(%s, %s) = %q, want %q", c.tool, c.in, got, c.want)
		}
	}

	// 3-byte runes: 512 is not a boundary (512 = 170*3 + 2), so the cut backs up.
	in, _ := json.Marshal(map[string]string{"command": strings.Repeat("€", 300)})
	got := Summary("Bash", in)
	if !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("bad truncation: %q", got)
	}
	if body := strings.TrimSuffix(got, "…"); len(body) != 510 || strings.Count(body, "€") != 170 {
		t.Errorf("body is %d bytes", len(body))
	}
	if exact := strings.Repeat("a", 512); Truncate(exact, 512) != exact {
		t.Error("512 bytes must not be cut")
	}
	if Truncate(strings.Repeat("a", 513), 512) != strings.Repeat("a", 512)+"…" {
		t.Error("513 bytes must be cut")
	}
}

func TestClamp(t *testing.T) {
	r := rec(0, "s", Deny)
	r.Reason = strings.Repeat("é", 5000)
	r.Summary = strings.Repeat("x", 9000)
	r.Rules = make([]Rule, 100)
	r.Clamp()
	if err := r.Validate(); err != nil {
		t.Fatalf("clamped record invalid: %v", err)
	}
	if !utf8.ValidString(r.Reason) {
		t.Error("reason cut inside a rune")
	}
}

func TestWriterModesAndLines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "audit")
	path := filepath.Join(dir, DaemonFile)
	w, err := NewWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", fi.Mode().Perm())
	}

	const n = 200
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rec(i, "s", Allow)
			r.Reason = strings.Repeat("long ", 400)
			r.Time = r.Time.In(time.FixedZone("x", 3600))
			if err := w.Write(r); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(path)
	lines := bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
	if len(lines) != n {
		t.Fatalf("%d lines, want %d", len(lines), n)
	}
	for _, l := range lines {
		var r Record
		if err := json.Unmarshal(l, &r); err != nil || r.Validate() != nil {
			t.Fatalf("damaged line %q: %v", l, err)
		}
		if !strings.Contains(string(l), `Z"`) {
			t.Fatalf("time is not UTC: %s", l)
		}
	}
	if err := w.Close(); err != nil || w.Write(rec(0, "s", Allow)) == nil {
		t.Error("a closed writer must refuse writes")
	}
}

func TestWriterRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "policy.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	if w, err := NewWriter(link); err == nil {
		w.Close()
		t.Fatal("followed a symlink")
	}
	if fi, _ := os.Stat(target); fi.Size() != 0 {
		t.Error("target was written")
	}
	if _, err := Read(dir, Filter{}); err == nil {
		t.Error("Read followed a symlink")
	}
}

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func line(r Record) string { b, _ := json.Marshal(r); return string(b) }

func TestReadMergeFilterLimit(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, DaemonFile),
		line(rec(1, "a", Allow)), "not json", line(rec(5, "b", Deny)), `{"decision":"bogus","time":"2026-11-20T10:00:00Z"}`,
		strings.Repeat("x", maxLine+10))
	writeLines(t, filepath.Join(dir, FallbackFile), line(rec(3, "a", Deny)), line(rec(7, "a", Ask)), `{"time":`)

	res, err := Read(dir, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 4 {
		t.Errorf("skipped = %d, want 4", res.Skipped)
	}
	var got []string
	for _, r := range res.Records {
		got = append(got, r.ToolUseID)
	}
	if strings.Join(got, ",") != "t1,t3,t5,t7" {
		t.Errorf("order = %v", got)
	}
	if r, _ := Read(dir, Filter{Session: "a"}); len(r.Records) != 3 {
		t.Errorf("session filter: %d", len(r.Records))
	}
	if r, _ := Read(dir, Filter{Decision: Deny}); len(r.Records) != 2 {
		t.Errorf("decision filter: %d", len(r.Records))
	}
	if r, _ := Read(dir, Filter{Since: t0.Add(3 * time.Second)}); len(r.Records) != 3 {
		t.Errorf("since filter: %d", len(r.Records))
	}
	r, _ := Read(dir, Filter{Limit: 2})
	if len(r.Records) != 2 || r.Records[0].ToolUseID != "t5" || r.Records[1].ToolUseID != "t7" {
		t.Errorf("limit keeps the newest: %+v", r.Records)
	}
	if r, err := Read(filepath.Join(dir, "none"), Filter{}); err != nil || len(r.Records) != 0 || r.Records == nil {
		t.Errorf("missing dir: %+v, %v", r, err)
	}
}

func TestLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Append(rec(1, "s", Allow)); err != nil {
		t.Fatal(err)
	}
	if r, err := l.Read(Filter{}); err != nil || len(r.Records) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
}
