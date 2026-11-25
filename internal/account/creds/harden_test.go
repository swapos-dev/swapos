package creds

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func outsideWithSecret(t *testing.T) (dir, secret string, check func()) {
	t.Helper()
	dir = t.TempDir()
	secret = filepath.Join(dir, "secret")
	mustWrite(t, secret, credV2, 0o644)
	if err := os.Chmod(secret, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, secret, func() {
		t.Helper()
		fi, err := os.Stat(secret)
		if err != nil || fi.Mode().Perm() != 0o644 || mustRead(t, secret) != credV2 {
			t.Errorf("file outside the run copy changed (%v)", err)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 1 {
			t.Errorf("entries were created outside: %d", len(ents))
		}
	}
}

// Item 1: the config dir is opened only through the root-owned handles, and a
// name swapped between the Lstat and the open is refused.
func TestOpenConfigRootRefusesSwappedNames(t *testing.T) {
	t.Cleanup(func() { testHookAfterLstat = nil })
	swaps := map[string]func(t *testing.T, acct, outside string){
		"symlink to a directory outside": func(t *testing.T, acct, outside string) {
			mustRename(t, filepath.Join(acct, "config"), filepath.Join(acct, "config.real"))
			mustSymlink(t, outside, filepath.Join(acct, "config"))
		},
		"another directory (exchange)": func(t *testing.T, acct, outside string) {
			mustRename(t, filepath.Join(acct, "config"), filepath.Join(acct, "config.real"))
			mustMkdir(t, filepath.Join(acct, "config"), 0o700)
		},
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			m, _, _, run := newMat(t)
			_, rel, err := m.Acquire(ctx, "a", realUID())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { testHookAfterLstat = nil; _ = rel() }()
			cr, err := m.OpenConfigRoot("a")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cr.Stat(CredentialsFile); err != nil {
				t.Error("config root is not on the config dir")
			}
			cr.Close()

			outside, _, check := outsideWithSecret(t)
			acct := filepath.Join(run, "a")
			testHookAfterLstat = func(display string) {
				if strings.HasSuffix(display, filepath.Join("a", "config")) {
					testHookAfterLstat = nil
					swap(t, acct, outside)
				}
			}
			if cr, err := m.OpenConfigRoot("a"); !errors.Is(err, ErrInsecure) {
				if cr != nil {
					cr.Close()
				}
				t.Fatalf("err = %v, want ErrInsecure", err)
			}
			check()
		})
	}
	t.Run("account dir swapped for a symlink", func(t *testing.T) {
		m, _, _, run := newMat(t)
		_, rel, err := m.Acquire(ctx, "a", realUID())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { testHookAfterLstat = nil; _ = rel() }()
		outside, _, check := outsideWithSecret(t)
		testHookAfterLstat = func(display string) {
			if strings.HasSuffix(display, string(filepath.Separator)+"a") {
				testHookAfterLstat = nil
				mustRename(t, filepath.Join(run, "a"), filepath.Join(run, "a.real"))
				mustSymlink(t, outside, filepath.Join(run, "a"))
			}
		}
		if cr, err := m.OpenConfigRoot("a"); !errors.Is(err, ErrInsecure) {
			if cr != nil {
				cr.Close()
			}
			t.Fatalf("err = %v", err)
		}
		check()
	})
}

func mustRename(t *testing.T, a, b string) {
	t.Helper()
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// Item 2: a hard link to a file outside the tree is refused and its target is
// left alone.
func TestHardlinksAreRefused(t *testing.T) {
	t.Run("handOver", func(t *testing.T) {
		m, _, _, run := newMat(t)
		_, secret, check := outsideWithSecret(t)
		cfg := filepath.Join(run, "a", "config")
		mustMkdir(t, cfg, 0o700)
		if err := os.Link(secret, filepath.Join(cfg, "projects.json")); err != nil {
			t.Skipf("hard links not possible here: %v", err)
		}
		if _, _, err := m.Acquire(ctx, "a", realUID()); !errors.Is(err, ErrInsecure) {
			t.Fatalf("err = %v", err)
		}
		check() // mode 0644 and content unchanged
	})
	t.Run("read of an allowlisted file", func(t *testing.T) {
		m, _, root, run := newMat(t)
		dir, rel, err := m.Acquire(ctx, "a", realUID())
		if err != nil {
			t.Fatal(err)
		}
		_, secret, _ := outsideWithSecret(t)
		if err := os.Chmod(secret, 0o600); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, CredentialsFile)
		_ = os.Remove(p)
		if err := os.Link(secret, p); err != nil {
			t.Skipf("hard links not possible here: %v", err)
		}
		if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Fatalf("Sync = %v", err)
		}
		if _, err := m.ReadConfigFile("a", CredentialsFile); !errors.Is(err, ErrInsecure) {
			t.Errorf("ReadConfigFile = %v", err)
		}
		if err := rel(); !errors.Is(err, ErrInsecure) {
			t.Errorf("release = %v", err)
		}
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
			t.Error("source changed")
		}
		if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
			t.Error("copy deleted")
		}
		if mustRead(t, secret) != credV2 {
			t.Error("target changed")
		}
	})
}

func TestCheckProtectedHardlinks(t *testing.T) {
	old := protectedHardlinksPath
	defer func() { protectedHardlinksPath = old }()
	p := filepath.Join(t.TempDir(), "ph")
	protectedHardlinksPath = p
	if err := CheckProtectedHardlinks(); err == nil {
		t.Error("missing file accepted")
	}
	mustWrite(t, p, "0\n", 0o644)
	if err := CheckProtectedHardlinks(); err == nil {
		t.Error("0 accepted")
	}
	mustWrite(t, p, "1\n", 0o644)
	if err := CheckProtectedHardlinks(); err != nil {
		t.Error(err)
	}
}

// Item 3: handOver is bounded.
func TestHandOverBounds(t *testing.T) {
	save := [3]int{handOverMaxDepth, handOverMaxPerDir, handOverMaxEntries}
	t.Cleanup(func() { handOverMaxDepth, handOverMaxPerDir, handOverMaxEntries = save[0], save[1], save[2] })
	cases := map[string]struct {
		set   func()
		build func(t *testing.T, cfg string)
	}{
		"depth": {func() { handOverMaxDepth = 3 }, func(t *testing.T, cfg string) {
			mustMkdir(t, filepath.Join(cfg, "1", "2", "3", "4", "5"), 0o700)
		}},
		"entries per dir": {func() { handOverMaxPerDir = 3 }, func(t *testing.T, cfg string) {
			for i := 0; i < 5; i++ {
				mustWrite(t, filepath.Join(cfg, fmt.Sprintf("f%d", i)), "x", 0o600)
			}
		}},
		"total": {func() { handOverMaxEntries = 6 }, func(t *testing.T, cfg string) {
			for i := 0; i < 3; i++ {
				mustMkdir(t, filepath.Join(cfg, fmt.Sprintf("d%d", i)), 0o700)
				for j := 0; j < 3; j++ {
					mustWrite(t, filepath.Join(cfg, fmt.Sprintf("d%d", i), fmt.Sprintf("f%d", j)), "x", 0o600)
				}
			}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			handOverMaxDepth, handOverMaxPerDir, handOverMaxEntries = save[0], save[1], save[2]
			m, _, _, run := newMat(t)
			cfg := filepath.Join(run, "a", "config")
			mustMkdir(t, cfg, 0o700)
			c.build(t, cfg)
			c.set()
			if _, _, err := m.Acquire(ctx, "a", realUID()); !errors.Is(err, ErrInsecure) {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
				t.Error("copy deleted")
			}
		})
	}
}

// Item 5: a job-written credentials file enters the source only as a refresh.
func TestCheckRefresh(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	mk := func(extra string, exp time.Time, top string) string {
		return fmt.Sprintf(`{%s"claudeAiOauth":{"accessToken":"t","refreshToken":"r"%s,"expiresAt":%d}}`, top, extra, exp.UnixMilli())
	}
	stored := mk(`,"subscriptionType":"max"`, now.Add(time.Hour), `"organizationUuid":"o1",`)
	cases := []struct {
		name string
		run  string
		ok   bool
	}{
		{"plain refresh", mk(`,"subscriptionType":"max"`, now.Add(8*time.Hour), `"organizationUuid":"o1",`), true},
		{"same expiry", mk(`,"subscriptionType":"max"`, now.Add(time.Hour), `"organizationUuid":"o1",`), false},
		{"older expiry", mk(`,"subscriptionType":"max"`, now.Add(time.Minute), `"organizationUuid":"o1",`), false},
		{"30 days is the limit", mk(`,"subscriptionType":"max"`, now.Add(30*24*time.Hour), `"organizationUuid":"o1",`), true},
		{"31 days ahead", mk(`,"subscriptionType":"max"`, now.Add(31*24*time.Hour), `"organizationUuid":"o1",`), false},
		{"identity member changed", mk(`,"subscriptionType":"pro"`, now.Add(8*time.Hour), `"organizationUuid":"o1",`), false},
		{"identity member dropped", mk(``, now.Add(8*time.Hour), `"organizationUuid":"o1",`), false},
		{"top-level identity changed", mk(`,"subscriptionType":"max"`, now.Add(8*time.Hour), `"organizationUuid":"o2",`), false},
		{"top-level identity dropped", mk(`,"subscriptionType":"max"`, now.Add(8*time.Hour), ``), false},
		{"no expiresAt", `{"claudeAiOauth":{"accessToken":"t","subscriptionType":"max"},"organizationUuid":"o1"}`, false},
	}
	for _, c := range cases {
		err := checkRefresh([]byte(stored), []byte(c.run), now)
		if c.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInsecure)) {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	// a stored file that is not a baseline accepts anything valid
	if err := checkRefresh([]byte(`{"claudeAiOauth":{"accessToken":"s"}}`), []byte(mk("", now.Add(time.Hour), "")), now); err != nil {
		t.Error(err)
	}
}

func TestSyncStoresOnlyARefreshAndKeepsPrev(t *testing.T) {
	oldNow := nowFn
	nowFn = func() time.Time { return time.UnixMilli(5000) }
	defer func() { nowFn = oldNow }()
	stored := `{"organizationUuid":"o1","claudeAiOauth":{"accessToken":"s1","expiresAt":1000,"subscriptionType":"max"}}`
	good := `{"organizationUuid":"o1","claudeAiOauth":{"accessToken":"s2","expiresAt":2000,"subscriptionType":"max"}}`
	other := `{"organizationUuid":"o2","claudeAiOauth":{"accessToken":"x","expiresAt":3000,"subscriptionType":"max"}}`
	m, _, root, run := newMatWith(t, stored, profV1)
	dir, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, CredentialsFile)

	mustWrite(t, p, other, 0o600)
	if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Fatalf("another login: %v", err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != stored {
		t.Fatal("source overwritten by another login")
	}
	if m.InsecureCount() == 0 {
		t.Error("no alert")
	}
	if err := rel(); !errors.Is(err, ErrInsecure) {
		t.Fatalf("release = %v", err) // blocked: the copy is kept
	}
	if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
		t.Fatal("copy deleted")
	}
	if err := m.Discard("a"); err != nil {
		t.Fatal(err)
	}

	dir, rel, err = m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, CredentialsFile), good, 0o600)
	if err := rel(); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != good {
		t.Error("refresh not stored")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile+".prev")) != stored {
		t.Error(".prev of the source not kept")
	}
}

func TestReadConfigFile(t *testing.T) {
	m, _, _, _ := newMat(t)
	if _, err := m.ReadConfigFile("a", CredentialsFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no run copy: %v", err)
	}
	_, rel, err := m.Acquire(ctx, "a", realUID())
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	b, err := m.ReadConfigFile("a", CredentialsFile)
	if err != nil || string(b) != credV1 {
		t.Errorf("read = %q, %v", b, err)
	}
	if _, err := m.ReadConfigFile("a", "settings.json"); !errors.Is(err, ErrBadFile) {
		t.Errorf("other file: %v", err)
	}
	if _, err := m.ReadConfigFile("A", CredentialsFile); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad account: %v", err)
	}
	_ = syscall.Getpid
}
