package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAccountLogAppendsOwnerOnlyLines(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audit")
	l, err := OpenAccounts(dir)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := l.AppendAccount(AccountRecord{Time: time.Date(2026, 12, 1, 12, 0, 0, 0, time.FixedZone("x", 3600)),
				Route: "POST /v1/accounts/{name}/drain", Account: "main", PeerUID: 0, PeerPID: 42, Result: "ok", Status: 200})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.AppendAccount(AccountRecord{}); err == nil {
		t.Fatal("write after close succeeded")
	}
	path := filepath.Join(dir, AccountsFile)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi, err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir: %v %v", fi, err)
	}
	f, _ := os.Open(path)
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r AccountRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.Account != "main" || r.PeerPID != 42 || r.Time.Location() != time.UTC {
			t.Fatalf("line %q: %+v %v", sc.Text(), r, err)
		}
		n++
	}
	if n != 20 {
		t.Fatalf("%d lines, want 20", n)
	}
}

func TestAccountLogRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, AccountsFile)); err != nil {
		t.Fatal(err)
	}
	if l, err := OpenAccounts(dir); err == nil {
		l.Close()
		t.Fatal("followed a symlink")
	}
}
