package outstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state", "outputs.db"))
	if err != nil {
		t.Fatalf("Open: %v (FTS5 unavailable?)", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d alpha\n", i)
	}
	return b.String()
}

func TestFTS5Available(t *testing.T) {
	s := openTemp(t)
	if _, err := s.db.Exec(`SELECT * FROM chunks WHERE chunks MATCH 'x'`); err != nil {
		t.Fatal(err)
	}
}

func TestRoundTrip(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	body := numbered(100)
	h, err := s.Put(ctx, Record{SessionID: "s1", ToolUseID: "t1", ToolName: "Bash", Command: "make test", Stream: "stdout", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != len("out_")+12 || !strings.HasPrefix(h, "out_") || h != strings.ToLower(h) {
		t.Fatalf("bad handle %q", h)
	}
	r, err := s.Get(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if r.Body != body || r.Lines != 100 || r.Bytes != len(body) || r.Command != "make test" || r.Stream != "stdout" || r.ToolUseID != "t1" {
		t.Fatalf("unexpected record %+v", r)
	}
	if _, err := s.Get(ctx, "out_000000000000"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	recs, err := s.List(ctx, 5)
	if err != nil || len(recs) != 1 || recs[0].Handle != h || recs[0].Body != "" {
		t.Fatalf("List: %v %+v", err, recs)
	}
}

func TestLinesClamp(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	h, _ := s.Put(ctx, Record{Body: "a\nb\nc\nd\n"})
	cases := []struct {
		from, to int
		want     string
	}{
		{2, 3, "b\nc"},
		{0, 2, "a\nb"},
		{-5, 100, "a\nb\nc\nd"},
		{3, 100, "c\nd"},
		{5, 9, ""},
		{3, 2, ""},
	}
	for _, c := range cases {
		got, err := s.Lines(ctx, h, c.from, c.to)
		if err != nil || got != c.want {
			t.Errorf("Lines(%d,%d) = %q, %v; want %q", c.from, c.to, got, err, c.want)
		}
	}
	if _, err := s.Lines(ctx, "nope", 1, 2); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestSearch(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	var b strings.Builder
	for i := 1; i <= 120; i++ {
		if i == 95 {
			b.WriteString("FAIL TestWidget: boom\n")
		} else {
			fmt.Fprintf(&b, "ok line %d\n", i)
		}
	}
	h1, _ := s.Put(ctx, Record{Body: b.String()})
	h2, _ := s.Put(ctx, Record{Body: "something else entirely\n"})

	hits, err := s.Search(ctx, h1, "boom", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("hits=%v err=%v", hits, err)
	}
	if hits[0].Handle != h1 || hits[0].FirstLine != 81 || hits[0].LastLine != 120 || !strings.Contains(hits[0].Snippet, "boom") {
		t.Fatalf("hit %+v", hits[0])
	}
	if hits, _ := s.Search(ctx, "", "entirely", 10); len(hits) != 1 || hits[0].Handle != h2 {
		t.Fatalf("global search: %+v", hits)
	}
	if hits, err := s.Search(ctx, h2, "boom", 10); err != nil || len(hits) != 0 {
		t.Fatalf("scoped search: %v %v", hits, err)
	}
}

func TestSearchHostileQueries(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	h, _ := s.Put(ctx, Record{Body: "alpha beta\nNEAR things OR stuff\nfoo-bar\n"})
	for _, q := range []string{`"`, `""`, `*`, `NEAR(`, `OR`, `-`, `a OR`, `foo-bar`, `(`, `)`, `col:x`, `^x`, `"unterminated`, `AND NOT`, `\`, `'`} {
		if _, err := s.Search(ctx, h, q, 5); err != nil {
			t.Errorf("query %q: %v", q, err)
		}
	}
	if hits, _ := s.Search(ctx, h, "NEAR", 5); len(hits) != 1 {
		t.Errorf("literal NEAR should match as a word: %v", hits)
	}
	if _, err := s.Search(ctx, h, "   ", 5); err == nil {
		t.Error("empty query should be an error")
	}
}

func TestPruneBySizeAndAge(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	now := time.Now()
	s.now = func() time.Time { return now }
	s.MaxBytes, s.MaxAge = 0, 0 // no automatic pruning while seeding

	old, _ := s.Put(ctx, Record{CreatedAt: now.Add(-10 * 24 * time.Hour), Body: strings.Repeat("o", 10) + "\n"})
	a, _ := s.Put(ctx, Record{CreatedAt: now.Add(-3 * time.Hour), Body: strings.Repeat("a", 99) + "\n"})
	b, _ := s.Put(ctx, Record{CreatedAt: now.Add(-2 * time.Hour), Body: strings.Repeat("b", 99) + "\n"})
	c, _ := s.Put(ctx, Record{CreatedAt: now.Add(-1 * time.Hour), Body: strings.Repeat("c", 99) + "\n"})

	if err := s.Prune(ctx, 0, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, old); err != ErrNotFound {
		t.Fatalf("old should be pruned by age: %v", err)
	}
	if hits, _ := s.Search(ctx, old, "oooooooooo", 5); len(hits) != 0 {
		t.Fatal("index entries of pruned output must go too")
	}
	// 3 x 100 bytes, limit 250 -> drop only the oldest (a).
	if err := s.Prune(ctx, 250, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, a); err != ErrNotFound {
		t.Fatalf("a should be pruned by size: %v", err)
	}
	for _, h := range []string{b, c} {
		if _, err := s.Get(ctx, h); err != nil {
			t.Fatalf("%s should survive: %v", h, err)
		}
	}
}

func TestPutPrunesButKeepsNewest(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	s.MaxBytes = 150
	h1, _ := s.Put(ctx, Record{CreatedAt: time.Now().Add(-time.Minute), Body: strings.Repeat("x", 100) + "\n"})
	h2, err := s.Put(ctx, Record{Body: strings.Repeat("y", 300) + "\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, h1); err != ErrNotFound {
		t.Fatal("older record should have been pruned")
	}
	if _, err := s.Get(ctx, h2); err != nil {
		t.Fatalf("record just written must survive: %v", err)
	}
}

func TestPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "outputs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Put(context.Background(), Record{Body: "x\n"}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %o, want %o", p, got, want)
		}
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if fi, err := os.Stat(path + suffix); err == nil && fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is accessible to others: %o", suffix, fi.Mode().Perm())
		}
	}
}

func TestConcurrentPuts(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	handles := make([]string, 8)
	errs := make([]error, 8)
	for i := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handles[i], errs[i] = s.Put(ctx, Record{Body: numbered(50 + i)})
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, h := range handles {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if seen[h] {
			t.Fatalf("duplicate handle %s", h)
		}
		seen[h] = true
		if r, err := s.Get(ctx, h); err != nil || r.Lines != 50+i {
			t.Fatalf("%s: %v %+v", h, err, r.Lines)
		}
	}
}

func TestSecondProcessStyleOpen(t *testing.T) {
	// Two Store values on the same file (as two hook processes would be) both work.
	path := filepath.Join(t.TempDir(), "o.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	ha, err := a.Put(ctx, Record{Body: "from a\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get(ctx, ha); err != nil {
		t.Fatal(err)
	}
}
