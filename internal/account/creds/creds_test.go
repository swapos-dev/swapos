package creds

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	secret = "sk-ant-FAKE-TOKEN-do-not-leak"
	profV1 = `{"userID":"u1"}`
	profA  = `{"oauthAccount":{"accountUuid":"uuid-A"},"userID":"u1"}`
)

func cred(tok string, exp int) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"%s-%s","expiresAt":%d}}`, secret, tok, exp)
}

var (
	credV1 = cred("v1", 1000)
	credV2 = cred("v2", 2000)
	credV3 = cred("v3", 3000)
	ctx    = context.Background()
)

func mustWrite(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func mustMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// replace swaps a file the way Claude Code might: atomically, so a reader
// never sees a torn file.
func replace(t *testing.T, dir, name, data string) {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := writeIn(r, name, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func noLeak(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks file content: %v", err)
	}
}

func newSourceWith(t *testing.T, c, p string) (*FileSource, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "accounts")
	mustMkdir(t, filepath.Join(root, "a"), 0o700)
	mustWrite(t, filepath.Join(root, "a", CredentialsFile), c, 0o600)
	mustWrite(t, filepath.Join(root, "a", ProfileFile), p, 0o600)
	return &FileSource{Dir: root}, root
}

// newSource returns a FileSource with a valid account "a" holding credV1+profV1.
func newSource(t *testing.T) (*FileSource, string) { return newSourceWith(t, credV1, profV1) }

func newMatWith(t *testing.T, c, p string) (*Materializer, *FileSource, string, string) {
	t.Helper()
	src, root := newSourceWith(t, c, p)
	run := filepath.Join(t.TempDir(), "run", "accounts")
	return &Materializer{RunDir: run, Source: src}, src, root, run
}

func newMat(t *testing.T) (*Materializer, *FileSource, string, string) {
	return newMatWith(t, credV1, profV1)
}

func TestValidAccount(t *testing.T) {
	for _, ok := range []string{"a", "work-1", "x_y", "0abc", strings.Repeat("a", 32)} {
		if err := ValidAccount(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "A", "-a", "_a", "a/b", "..", "a.b", "a b", strings.Repeat("a", 33), "é"} {
		if err := ValidAccount(bad); !errors.Is(err, ErrBadAccount) {
			t.Errorf("%q accepted (err=%v)", bad, err)
		}
	}
}

func TestValidateFile(t *testing.T) {
	bad := map[string][]string{
		CredentialsFile: {"", "null", "[]", `"x"`, "{}", `{"claudeAiOauth":null}`, `{"claudeAiOauth":{}}`,
			`{"claudeAiOauth":{"accessToken":""}}`, `{"claudeAiOauth":{"accessToken":5}}`, `{"claudeAiOauth":{"accessToken":"t"`,
			`{"claudeAiOauth":[1]}`},
		ProfileFile: {"", "null", "[]", `"x"`, `{"a":`, "nope"},
	}
	for name, list := range bad {
		for _, b := range list {
			if err := validateFile(name, []byte(b)); !errors.Is(err, ErrBadFile) {
				t.Errorf("%s accepted %q", name, b)
			}
		}
	}
	for name, b := range map[string]string{CredentialsFile: credV1, ProfileFile: profV1, "x": credV1} {
		err := validateFile(name, []byte(b))
		if (name == "x") != (err != nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// caps
	big := strings.Repeat("x", maxCredentialsSize)
	if err := validateFile(CredentialsFile, []byte(`{"claudeAiOauth":{"accessToken":"`+big+`"}}`)); !errors.Is(err, ErrBadFile) {
		t.Error("oversize credentials accepted")
	}
	if err := validateFile(ProfileFile, []byte(`{"a":"`+strings.Repeat("x", 2<<20)+`"}`)); err != nil {
		t.Errorf("2 MiB profile rejected: %v", err)
	}
	if maxSize(CredentialsFile+prevSuffix) != maxCredentialsSize || maxSize(ProfileFile) != maxProfileSize {
		t.Error("maxSize")
	}
	// expiresAt that is not a number is ignored, the file stays valid
	ci := parseCredentials([]byte(`{"claudeAiOauth":{"accessToken":"t","expiresAt":"soon"}}`))
	if !ci.ok || ci.hasExp {
		t.Errorf("ci = %+v", ci)
	}
	if profileUUID([]byte(`{"oauthAccount":"x"}`)) != "" || profileUUID([]byte(`{"oauthAccount":{"accountUuid":"u"}}`)) != "u" ||
		profileUUID([]byte("nope")) != "" || profileUUID([]byte(profV1)) != "" {
		t.Error("profileUUID")
	}
}

func TestFileSourceLoad(t *testing.T) {
	s, _ := newSource(t)
	f, err := s.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if string(f[CredentialsFile]) != credV1 || string(f[ProfileFile]) != profV1 || len(f) != 2 {
		t.Errorf("unexpected files: %d", len(f))
	}
	if _, err := s.Load(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing account: %v", err)
	}
	if _, err := (&FileSource{Dir: filepath.Join(t.TempDir(), "none")}).Load(ctx, "a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing dir: %v", err)
	}
	if _, err := s.Load(ctx, "../a"); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad name: %v", err)
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Load(c, "a"); err == nil {
		t.Error("cancelled ctx accepted")
	}
	if err := s.Store(c, "a", Files{}); err == nil {
		t.Error("cancelled ctx accepted by Store")
	}
}

func TestFileSourceLoadOptionalAndForeignFiles(t *testing.T) {
	s, root := newSource(t)
	if err := os.Remove(filepath.Join(root, "a", ProfileFile)); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "a", "settings.json"), "{}", 0o600)
	f, err := s.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 1 || f[CredentialsFile] == nil {
		t.Errorf("files = %d", len(f))
	}
}

func TestFileSourceWrongModes(t *testing.T) {
	cases := []struct {
		name string
		fn   func(root string)
	}{
		{"dir group-readable", func(r string) { _ = os.Chmod(r, 0o750) }},
		{"account dir other-readable", func(r string) { _ = os.Chmod(filepath.Join(r, "a"), 0o705) }},
		{"credentials 0644", func(r string) { _ = os.Chmod(filepath.Join(r, "a", CredentialsFile), 0o644) }},
		{"credentials 0640", func(r string) { _ = os.Chmod(filepath.Join(r, "a", CredentialsFile), 0o640) }},
		{"profile 0666", func(r string) { _ = os.Chmod(filepath.Join(r, "a", ProfileFile), 0o666) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, root := newSource(t)
			c.fn(root)
			_, err := s.Load(ctx, "a")
			if !errors.Is(err, ErrInsecure) {
				t.Fatalf("Load err = %v, want ErrInsecure", err)
			}
			noLeak(t, err)
		})
	}
}

func TestFileSourceStoreRefusesBadDirs(t *testing.T) {
	s, root := newSource(t)
	_ = os.Chmod(filepath.Join(root, "a"), 0o770)
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); !errors.Is(err, ErrInsecure) {
		t.Fatalf("err = %v", err)
	}
	if got := mustRead(t, filepath.Join(root, "a", CredentialsFile)); got != credV1 {
		t.Error("file changed despite refusal")
	}
}

func TestFileSourceForeignOwner(t *testing.T) {
	s, _ := newSource(t)
	old := euid
	euid = func() int { return old() + 4242 }
	defer func() { euid = old }()
	_, err := s.Load(ctx, "a")
	if !errors.Is(err, ErrInsecure) || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("err = %v", err)
	}
}

func TestFileSourceSymlinks(t *testing.T) {
	t.Run("account dir", func(t *testing.T) {
		s, root := newSource(t)
		real := filepath.Join(t.TempDir(), "real")
		mustMkdir(t, real, 0o700)
		mustWrite(t, filepath.Join(real, CredentialsFile), credV1, 0o600)
		if err := os.Symlink(real, filepath.Join(root, "b")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load(ctx, "b"); !errors.Is(err, ErrInsecure) {
			t.Errorf("Load err = %v", err)
		}
		if err := s.Store(ctx, "b", Files{CredentialsFile: []byte(credV2)}); !errors.Is(err, ErrInsecure) {
			t.Errorf("Store err = %v", err)
		}
		if got := mustRead(t, filepath.Join(real, CredentialsFile)); got != credV1 {
			t.Error("write went through a symlinked dir")
		}
	})
	t.Run("root dir", func(t *testing.T) {
		_, root := newSource(t)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(root, link); err != nil {
			t.Fatal(err)
		}
		if _, err := (&FileSource{Dir: link}).Load(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("file", func(t *testing.T) {
		s, root := newSource(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		mustWrite(t, target, credV1, 0o600)
		p := filepath.Join(root, "a", CredentialsFile)
		_ = os.Remove(p)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Fatalf("err = %v", err)
		}
		// Store replaces the link itself, never writes through it.
		if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, target); got != credV1 {
			t.Error("write went through a symlinked file")
		}
		if got := mustRead(t, p); got != credV2 {
			t.Error("link not replaced")
		}
	})
	t.Run("temp name planted as symlink", func(t *testing.T) {
		s, root := newSource(t)
		outside := filepath.Join(t.TempDir(), "outside")
		mustMkdir(t, outside, 0o700)
		// a symlinked sub-path cannot lead out: writes stay inside the root
		if err := os.Symlink(outside, filepath.Join(root, "a", "sub")); err != nil {
			t.Fatal(err)
		}
		if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
			t.Fatal(err)
		}
		if ents, _ := os.ReadDir(outside); len(ents) != 0 {
			t.Error("something was written outside the account dir")
		}
	})
}

func TestFileSourceNotRegularOrDir(t *testing.T) {
	s, root := newSource(t)
	p := filepath.Join(root, "a", CredentialsFile)
	_ = os.Remove(p)
	mustMkdir(t, p, 0o700)
	if _, err := s.Load(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Errorf("directory as credentials: %v", err)
	}
	mustWrite(t, filepath.Join(root, "f"), "x", 0o600)
	if _, err := s.Load(ctx, "f"); !errors.Is(err, ErrInsecure) {
		t.Errorf("file as account dir: %v", err)
	}
}

func TestFileSourceStore(t *testing.T) {
	s, root := newSource(t)
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, "a", CredentialsFile)
	if got := mustRead(t, p); got != credV2 {
		t.Error("not stored")
	}
	if got := mustRead(t, filepath.Join(root, "a", ProfileFile)); got != profV1 {
		t.Error("other file touched")
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %04o", fi.Mode().Perm())
	}
	ents, _ := os.ReadDir(filepath.Join(root, "a"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			t.Errorf("temp file left: %s", e.Name())
		}
	}
}

func TestStoreKeepsPrev(t *testing.T) {
	s, root := newSource(t)
	dir := filepath.Join(root, "a")
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
		t.Fatal(err)
	}
	prev := filepath.Join(dir, CredentialsFile+prevSuffix)
	if mustRead(t, prev) != credV1 {
		t.Error("prev not kept")
	}
	if fi, _ := os.Stat(prev); fi.Mode().Perm() != 0o600 {
		t.Errorf("prev mode %04o", fi.Mode().Perm())
	}
	// storing the same content again must not replace prev with itself
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, prev) != credV1 {
		t.Error("prev clobbered by an identical store")
	}
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV3), ProfileFile: []byte(profA)}); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, prev) != credV2 || mustRead(t, filepath.Join(dir, ProfileFile+prevSuffix)) != profV1 {
		t.Error("prev not rotated")
	}
	// an invalid current file is not a good copy
	mustWrite(t, filepath.Join(dir, CredentialsFile), "garbage", 0o600)
	if err := s.Store(ctx, "a", Files{CredentialsFile: []byte(credV1)}); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, prev) != credV2 {
		t.Error("garbage became the prev copy")
	}
	// .prev files are never loaded or synced
	f, err := s.Load(ctx, "a")
	if err != nil || len(f) != 2 {
		t.Errorf("load: %d %v", len(f), err)
	}
}

func TestFileSourceStoreCreatesDirs(t *testing.T) {
	old := umask(0)
	defer umask(old)
	s := &FileSource{Dir: filepath.Join(t.TempDir(), "new", "accounts")}
	if err := s.Store(ctx, "x", Files{CredentialsFile: []byte(credV1)}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{s.Dir, filepath.Join(s.Dir, "x")} {
		fi, err := os.Stat(d)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi, err)
		}
	}
	got, err := s.Load(ctx, "x")
	if err != nil || string(got[CredentialsFile]) != credV1 {
		t.Errorf("round trip: %v", err)
	}
}

func TestFileSourceStoreRejects(t *testing.T) {
	s, root := newSource(t)
	cases := map[string]Files{
		"foreign name":      {"settings.json": []byte("{}")},
		"path name":         {"../.credentials.json": []byte(credV2)},
		"not json":          {CredentialsFile: []byte("token=" + secret)},
		"json array":        {CredentialsFile: []byte(`["` + secret + `"]`)},
		"json string":       {CredentialsFile: []byte(`"` + secret + `"`)},
		"json null":         {CredentialsFile: []byte(`null`)},
		"no access token":   {CredentialsFile: []byte(`{"claudeAiOauth":{"refreshToken":"` + secret + `"}}`)},
		"empty access":      {CredentialsFile: []byte(`{"claudeAiOauth":{"accessToken":""}}`)},
		"truncated":         {CredentialsFile: []byte(`{"a":"` + secret)},
		"empty":             {CredentialsFile: nil},
		"profile not json":  {ProfileFile: []byte("nope " + secret)},
		"profile array":     {ProfileFile: []byte(`[1]`)},
		"one bad of 2":      {ProfileFile: []byte(profV1), CredentialsFile: []byte("nope")},
		"oversize profile":  {ProfileFile: make([]byte, maxProfileSize+1)},
		"oversize password": {CredentialsFile: []byte(`{"claudeAiOauth":{"accessToken":"` + strings.Repeat("x", maxCredentialsSize) + `"}}`)},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			err := s.Store(ctx, "a", f)
			if !errors.Is(err, ErrBadFile) {
				t.Fatalf("err = %v, want ErrBadFile", err)
			}
			noLeak(t, err)
		})
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 || mustRead(t, filepath.Join(root, "a", ProfileFile)) != profV1 {
		t.Error("files changed by a rejected batch")
	}
	if err := s.Store(ctx, "BAD", Files{}); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad account: %v", err)
	}
}

func TestFileSourceLoadRejectsInvalidStoredJSON(t *testing.T) {
	s, root := newSource(t)
	mustWrite(t, filepath.Join(root, "a", CredentialsFile), "garbage "+secret, 0o600)
	_, err := s.Load(ctx, "a")
	if !errors.Is(err, ErrBadFile) {
		t.Fatalf("err = %v", err)
	}
	noLeak(t, err)
}

func TestFileSourceOversizeOnDisk(t *testing.T) {
	s, root := newSource(t)
	mustWrite(t, filepath.Join(root, "a", CredentialsFile), strings.Repeat("x", maxCredentialsSize+10), 0o600)
	if _, err := s.Load(ctx, "a"); !errors.Is(err, ErrBadFile) {
		t.Errorf("err = %v", err)
	}
}

func TestDefaults(t *testing.T) {
	if (&FileSource{}).dir() != DefaultSourceDir {
		t.Error("default dir")
	}
	if (&Materializer{}).runDir() != DefaultRunDir {
		t.Error("default run dir")
	}
	if (&Materializer{}).ConfigDir("a") != filepath.Join(DefaultRunDir, "a", "config") {
		t.Error("ConfigDir")
	}
}

func TestSweepStaleTemps(t *testing.T) {
	s, root := newSource(t)
	dir := filepath.Join(root, "a")
	old := filepath.Join(dir, tmpPrefix+"old")
	fresh := filepath.Join(dir, tmpPrefix+"fresh")
	other := filepath.Join(dir, "keep.txt")
	for _, p := range []string{old, fresh, other} {
		mustWrite(t, p, "x", 0o600)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(old, past, past)
	_ = os.Chtimes(other, past, past)
	if _, err := s.Load(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(old); err == nil {
		t.Error("stale temp survived Load")
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s removed", p)
		}
	}
	// Prepare sweeps the run dir
	m, _, _, run := newMat(t)
	mustMkdir(t, filepath.Join(run, "a", "config"), 0o700)
	rold := filepath.Join(run, "a", "config", tmpPrefix+"dead")
	mustWrite(t, rold, "x", 0o600)
	_ = os.Chtimes(rold, past, past)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(rold); err == nil {
		t.Error("stale temp survived Prepare")
	}
}

func TestPrepare(t *testing.T) {
	old := umask(0)
	defer umask(old)
	m, _, _, run := newMat(t)
	dir, err := m.Prepare(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(run, "a", "config") || dir != m.ConfigDir("a") {
		t.Errorf("dir = %s", dir)
	}
	for _, d := range []string{run, dir} {
		fi, _ := os.Stat(d)
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %04o", d, fi.Mode().Perm())
		}
	}
	for name, want := range map[string]string{CredentialsFile: credV1, ProfileFile: profV1} {
		p := filepath.Join(dir, name)
		if mustRead(t, p) != want {
			t.Errorf("%s content", name)
		}
		fi, _ := os.Stat(p)
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %04o", name, fi.Mode().Perm())
		}
	}
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(dir, CredentialsFile)) != credV1 {
		t.Error("second Prepare changed content")
	}
}

func TestPrepareWithoutCredentialsLeavesNoDir(t *testing.T) {
	m, _, _, run := newMat(t)
	// the account has no stored login at all: Prepare fails and leaves nothing
	if _, err := m.Prepare(ctx, "missing"); err == nil {
		t.Fatal("Prepare succeeded without credentials")
	}
	if _, err := os.Lstat(filepath.Join(run, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("dir left behind (err=%v)", err)
	}
	// a dir that existed before is kept
	mustMkdir(t, filepath.Join(run, "missing"), 0o700)
	if _, err := m.Prepare(ctx, "missing"); err == nil {
		t.Fatal("Prepare succeeded without credentials")
	}
	if _, err := os.Lstat(filepath.Join(run, "missing")); err != nil {
		t.Errorf("pre-existing dir removed: %v", err)
	}
}

func TestEnsureRunDir(t *testing.T) {
	m, src, root, run := newMat(t)
	cp := filepath.Join(run, "a", "config", CredentialsFile)

	// no login in the source: nothing is created, no error
	mustMkdir(t, filepath.Join(root, "none"), 0o700)
	for _, acct := range []string{"none", "missing"} {
		wrote, err := m.EnsureRunDir(ctx, acct)
		if err != nil || wrote {
			t.Errorf("%s: wrote=%v err=%v", acct, wrote, err)
		}
		if _, err := os.Lstat(filepath.Join(run, acct)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: dir created (err=%v)", acct, err)
		}
	}

	// missing dir: materialized; second call is a no-op
	wrote, err := m.EnsureRunDir(ctx, "a")
	if err != nil || !wrote {
		t.Fatalf("missing dir: wrote=%v err=%v", wrote, err)
	}
	if mustRead(t, cp) != credV1 {
		t.Error("credentials content")
	}
	if wrote, err := m.EnsureRunDir(ctx, "a"); err != nil || wrote {
		t.Errorf("second call: wrote=%v err=%v", wrote, err)
	}

	// existing empty dir (the bug): materialized
	if err := os.Remove(cp); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(run, "a", "config", ProfileFile)); err != nil {
		t.Fatal(err)
	}
	if wrote, err := m.EnsureRunDir(ctx, "a"); err != nil || !wrote {
		t.Fatalf("empty dir: wrote=%v err=%v", wrote, err)
	}
	if mustRead(t, cp) != credV1 {
		t.Error("credentials content after empty dir")
	}

	// a re-login in the source (later expiry) reaches the run dir
	if err := src.Store(ctx, "a", Files{CredentialsFile: []byte(credV2)}); err != nil {
		t.Fatal(err)
	}
	if wrote, err := m.EnsureRunDir(ctx, "a"); err != nil || !wrote {
		t.Fatalf("re-login: wrote=%v err=%v", wrote, err)
	}
	if mustRead(t, cp) != credV2 {
		t.Error("re-login not materialized")
	}
	// the run dir's own newer token is never overwritten by an older source
	replace(t, filepath.Join(run, "a", "config"), CredentialsFile, credV3)
	if wrote, err := m.EnsureRunDir(ctx, "a"); err != nil || wrote {
		t.Errorf("newer run dir: wrote=%v err=%v", wrote, err)
	}
	if mustRead(t, cp) != credV3 {
		t.Error("newer run-dir token overwritten")
	}
}

func TestPrepareErrors(t *testing.T) {
	m, _, _, _ := newMat(t)
	if _, err := m.Prepare(ctx, "../a"); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad name: %v", err)
	}
	if _, err := m.Prepare(ctx, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing account: %v", err)
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.Prepare(c, "a"); err == nil {
		t.Error("cancelled ctx")
	}
	if _, err := (&Materializer{RunDir: t.TempDir()}).Prepare(ctx, "a"); err == nil {
		t.Error("nil source accepted")
	}
	nm := &Materializer{RunDir: t.TempDir()}
	if _, err := nm.Sync(ctx, "a"); err == nil {
		t.Error("nil source accepted by Sync")
	}
}

func TestPrepareRunDirChecks(t *testing.T) {
	t.Run("loose run dir", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, run, 0o755)
		if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("loose account dir", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, filepath.Join(run, "a"), 0o750)
		if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("symlinked account dir rejected through the root", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, run, 0o700)
		other := t.TempDir()
		if err := os.Symlink(other, filepath.Join(run, "a")); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
		if ents, _ := os.ReadDir(other); len(ents) != 0 {
			t.Error("files written through the symlink")
		}
	})
	t.Run("symlinked run dir", func(t *testing.T) {
		m, _, _, run := newMat(t)
		other := t.TempDir()
		mustMkdir(t, filepath.Dir(run), 0o700)
		if err := os.Symlink(other, run); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("symlinked run file", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, filepath.Join(run, "a", "config"), 0o700)
		target := filepath.Join(t.TempDir(), "t")
		mustWrite(t, target, credV1, 0o600)
		if err := os.Symlink(target, filepath.Join(run, "a", "config", CredentialsFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("err = %v", err)
		}
		if mustRead(t, target) != credV1 {
			t.Error("write went through the link")
		}
	})
}

func TestTmpfsRequirement(t *testing.T) {
	m, _, _, run := newMat(t)
	m.RequireTmpfs = true
	m.fsCheck = func(string) (bool, error) { return false, nil }
	_, err := m.Prepare(ctx, "a")
	if !errors.Is(err, ErrTmpfs) {
		t.Fatalf("err = %v, want ErrTmpfs", err)
	}
	if _, err := os.Lstat(run); err == nil {
		t.Error("run dir created on non-tmpfs")
	}
	// ancestor passes, the new run dir itself fails: it is removed again
	m.fsCheck = func(p string) (bool, error) { return p != run, nil }
	if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrTmpfs) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(run); err == nil {
		t.Error("run dir created by Prepare left behind")
	}
	// an existing run dir is never removed
	mustMkdir(t, run, 0o700)
	if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrTmpfs) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(run); err != nil {
		t.Error("pre-existing run dir removed")
	}
	m.fsCheck = func(string) (bool, error) { return false, errors.ErrUnsupported }
	if _, err := m.Prepare(ctx, "a"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("unsupported: %v", err)
	}
	m.fsCheck = func(string) (bool, error) { return true, nil }
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Errorf("tmpfs ok: %v", err)
	}
	m2, _, _, _ := newMat(t)
	m2.fsCheck = func(string) (bool, error) { t.Error("consulted"); return false, nil }
	if _, err := m2.Prepare(ctx, "a"); err != nil {
		t.Error(err)
	}
}

func TestOnTmpfsReal(t *testing.T) {
	ok, err := onTmpfs("/dev/shm")
	if err != nil {
		t.Skipf("statfs /dev/shm: %v", err)
	}
	if !ok {
		t.Skip("/dev/shm is not tmpfs on this host")
	}
	d, err := os.MkdirTemp("/dev/shm", "swapos-creds-test-")
	if err != nil {
		t.Skipf("cannot use /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	src, _ := newSource(t)
	m := &Materializer{RunDir: filepath.Join(d, "accounts"), Source: src, RequireTmpfs: true}
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("a"); err != nil {
		t.Fatal(err)
	}
}

func TestOnTmpfsStatfsError(t *testing.T) {
	if _, err := onTmpfs(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("expected statfs error")
	}
}

func TestSyncDetectsRefresh(t *testing.T) {
	m, src, root, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if changed, err := m.Sync(ctx, "a"); err != nil || changed {
		t.Fatalf("clean sync: changed=%v err=%v", changed, err)
	}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	changed, err := m.Sync(ctx, "a")
	if err != nil || !changed {
		t.Fatalf("sync after refresh: changed=%v err=%v", changed, err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("refresh not written back")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile+prevSuffix)) != credV1 {
		t.Error("no .prev after a sync")
	}
	f, err := src.Load(ctx, "a")
	if err != nil || string(f[CredentialsFile]) != credV2 {
		t.Errorf("source load: %v", err)
	}
	if changed, _ := m.Sync(ctx, "a"); changed {
		t.Error("second sync reports a change")
	}
}

func TestSyncBigProfileWithRotatedToken(t *testing.T) {
	big := `{"userID":"u1","history":"` + strings.Repeat("x", 2<<20) + `"}`
	m, _, root, run := newMatWith(t, credV1, big)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	changed, err := m.Sync(ctx, "a")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("rotated token not stored")
	}
	if mustRead(t, filepath.Join(root, "a", ProfileFile)) != big {
		t.Error("profile changed")
	}
	// and the 2 MiB profile itself may change along with the token
	big2 := strings.Replace(big, "u1", "u2", 1)
	mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), big2, 0o600)
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV3, 0o600)
	if changed, err := m.Sync(ctx, "a"); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if mustRead(t, filepath.Join(root, "a", ProfileFile)) != big2 || mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV3 {
		t.Error("both files not stored")
	}
}

func TestSyncFilesAreIndependent(t *testing.T) {
	bad := map[string]func(t *testing.T, p string){
		"oversize profile": func(t *testing.T, p string) {
			mustWrite(t, p, `{"a":"`+strings.Repeat("x", maxProfileSize)+`"}`, 0o600)
		},
		"invalid profile": func(t *testing.T, p string) { mustWrite(t, p, "nope "+secret, 0o600) },
		"insecure profile": func(t *testing.T, p string) {
			mustWrite(t, p, profV1+" ", 0o644)
		},
	}
	for name, mod := range bad {
		t.Run(name, func(t *testing.T) {
			m, _, root, run := newMat(t)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			mod(t, filepath.Join(run, "a", "config", ProfileFile))
			mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
			changed, err := m.Sync(ctx, "a")
			if err == nil || !changed {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			noLeak(t, err)
			if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
				t.Error("rotated token blocked by the bad profile")
			}
			if mustRead(t, filepath.Join(root, "a", ProfileFile)) != profV1 {
				t.Error("bad profile stored")
			}
		})
	}
	t.Run("bad credentials do not block the profile", func(t *testing.T) {
		m, _, root, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), "{broken "+secret, 0o600)
		mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), `{"userID":"changed"}`, 0o600)
		changed, err := m.Sync(ctx, "a")
		if !errors.Is(err, ErrBadFile) || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		noLeak(t, err)
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
			t.Error("invalid token stored")
		}
		if mustRead(t, filepath.Join(root, "a", ProfileFile)) != `{"userID":"changed"}` {
			t.Error("profile blocked by the bad credentials")
		}
	})
}

func TestIdentityPin(t *testing.T) {
	swapped := `{"oauthAccount":{"accountUuid":"uuid-B"},"userID":"u1"}`
	cases := map[string]string{
		"different uuid": swapped,
		"missing uuid":   `{"userID":"u1"}`,
		"invalid json":   "nope",
	}
	for name, prof := range cases {
		t.Run(name, func(t *testing.T) {
			m, _, root, run := newMatWith(t, credV1, profA)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
			mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), prof, 0o600)
			changed, err := m.Sync(ctx, "a")
			if !errors.Is(err, ErrIdentity) || changed {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 || mustRead(t, filepath.Join(root, "a", ProfileFile)) != profA {
				t.Error("source modified by an identity swap")
			}
			// Remove must not drop the unstored token; Discard is the explicit way out
			if err := m.Remove("a"); !errors.Is(err, ErrIdentity) {
				t.Errorf("Remove = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
				t.Error("run dir deleted")
			}
			if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrIdentity) {
				t.Errorf("Prepare = %v", err)
			}
			if err := m.Discard("a"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(run, "a")); err == nil {
				t.Error("Discard kept the dir")
			}
		})
	}
	t.Run("missing run profile", func(t *testing.T) {
		m, _, _, run := newMatWith(t, credV1, profA)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(run, "a", "config", ProfileFile))
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
		if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrIdentity) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("same uuid passes", func(t *testing.T) {
		m, _, root, run := newMatWith(t, credV1, profA)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		np := strings.Replace(profA, "u1", "u9", 1)
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
		mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), np, 0o600)
		if changed, err := m.Sync(ctx, "a"); err != nil || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if mustRead(t, filepath.Join(root, "a", ProfileFile)) != np {
			t.Error("profile not stored")
		}
	})
	t.Run("unpinned source accepts any profile", func(t *testing.T) {
		m, _, _, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), swapped, 0o600)
		if changed, err := m.Sync(ctx, "a"); err != nil || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
	})
	t.Run("nothing to store means no identity error", func(t *testing.T) {
		m, _, _, run := newMatWith(t, credV1, profA)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(run, "a", "config", ProfileFile))
		if changed, err := m.Sync(ctx, "a"); err != nil || changed {
			t.Errorf("changed=%v err=%v", changed, err)
		}
	})
}

func TestExpiresAtDecidesSourceVsRunDir(t *testing.T) {
	t.Run("source re-login wins in Prepare", func(t *testing.T) {
		m, _, root, run := newMatWith(t, credV1, profV1)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
		// operator logs in again in the source
		newProf := `{"userID":"relogin"}`
		mustWrite(t, filepath.Join(root, "a", CredentialsFile), credV3, 0o600)
		mustWrite(t, filepath.Join(root, "a", ProfileFile), newProf, 0o600)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV3 || mustRead(t, filepath.Join(run, "a", "config", ProfileFile)) != newProf {
			t.Error("run dir did not pick up the re-login")
		}
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV3 {
			t.Error("source overwritten")
		}
	})
	t.Run("stale run dir does not overwrite a re-login in Sync", func(t *testing.T) {
		m, _, root, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
		mustWrite(t, filepath.Join(root, "a", CredentialsFile), credV3, 0o600)
		if changed, err := m.Sync(ctx, "a"); err != nil || changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV3 {
			t.Error("re-login lost")
		}
		if err := m.Remove("a"); err != nil {
			t.Errorf("Remove of a superseded run dir: %v", err)
		}
	})
	for name, srcCred := range map[string]string{
		"source lacks expiresAt":     `{"claudeAiOauth":{"accessToken":"s"}}`,
		"source expiry is not a num": `{"claudeAiOauth":{"accessToken":"s","expiresAt":"x"}}`,
	} {
		t.Run("run dir wins on "+name, func(t *testing.T) {
			m, _, root, run := newMatWith(t, srcCred, profV1)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV2 || mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
				t.Error("run dir did not win")
			}
		})
	}
	// ADR-0014: a job-written file is a refresh only when it expires later than the
	// stored login; a tie or a missing expiresAt is rejected and the source kept.
	for name, runCred := range map[string]string{
		"tie":                     cred("other", 1000),
		"run dir lacks expiresAt": `{"claudeAiOauth":{"accessToken":"n"}}`,
	} {
		t.Run("source kept on "+name, func(t *testing.T) {
			m, _, root, run := newMat(t)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), runCred, 0o600)
			if _, err := m.Prepare(ctx, "a"); !errors.Is(err, ErrInsecure) {
				t.Fatalf("err = %v", err)
			}
			if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
				t.Error("source overwritten")
			}
			if m.InsecureCount() == 0 {
				t.Error("no alert")
			}
		})
	}
}

func TestPrepareKeepsRefreshedToken(t *testing.T) {
	m, _, root, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), `{"userID":"u2"}`, 0o600)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV2 {
		t.Error("refreshed token overwritten by the source")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 || mustRead(t, filepath.Join(root, "a", ProfileFile)) != `{"userID":"u2"}` {
		t.Error("refresh not synced first")
	}
}

func TestPrepareRestoresMissingAndBrokenProfile(t *testing.T) {
	m, _, _, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(run, "a", "config", ProfileFile))
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(run, "a", "config", ProfileFile)) != profV1 {
		t.Error("missing profile not restored")
	}
	mustWrite(t, filepath.Join(run, "a", "config", ProfileFile), "{torn", 0o600)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(run, "a", "config", ProfileFile)) != profV1 {
		t.Error("broken profile not restored")
	}
}

func TestPrepareBrokenCredentialsDoNotBlockProfile(t *testing.T) {
	m, _, root, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(run, "a", "config", CredentialsFile)
	mustWrite(t, p, "{trunc "+secret, 0o600)
	_ = os.Remove(filepath.Join(run, "a", "config", ProfileFile))
	_, err := m.Prepare(ctx, "a")
	if !errors.Is(err, ErrBadFile) {
		t.Fatalf("err = %v", err)
	}
	noLeak(t, err)
	if !strings.HasPrefix(mustRead(t, p), "{trunc") {
		t.Error("broken token replaced by an older one")
	}
	if mustRead(t, filepath.Join(run, "a", "config", ProfileFile)) != profV1 {
		t.Error("profile blocked by the broken token")
	}
	// Remove refuses (token differs and cannot be stored); Discard resets
	if err := m.Remove("a"); !errors.Is(err, ErrBadFile) {
		t.Errorf("Remove = %v", err)
	}
	if err := m.Discard("a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
		t.Error("source changed")
	}
	if _, err := m.Prepare(ctx, "a"); err != nil || mustRead(t, p) != credV1 {
		t.Errorf("re-prepare: %v", err)
	}
}

func TestRemoveSyncsThenDeletes(t *testing.T) {
	m, _, root, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	if err := m.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(run, "a")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("run dir not removed")
	}
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("refresh lost on Remove")
	}
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV2 {
		t.Error("re-prepare content")
	}
}

func TestRemoveRefusesUnstoredToken(t *testing.T) {
	m, src, _, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	m.Source = failingSource{Source: src, storeErr: boom}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	if err := m.Remove("a"); !errors.Is(err, boom) {
		t.Fatalf("Remove = %v", err)
	}
	if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV2 {
		t.Error("rotated token dropped although it was not stored")
	}
}

func TestRemoveWithInsecureFiles(t *testing.T) {
	// ADR-0014: an insecure file is never "safe to delete", even when the
	// credentials look equal to the source: Remove is blocked and reported.
	t.Run("credentials chmod-ed by the job, equal to source", func(t *testing.T) {
		m, _, _, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(filepath.Join(run, "a", "config", CredentialsFile), 0o644)
		if err := m.Remove("a"); !errors.Is(err, ErrInsecure) {
			t.Fatalf("Remove = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
			t.Error("run dir deleted")
		}
		if m.InsecureCount() == 0 || m.Insecure()["a"] == nil {
			t.Error("no alert state")
		}
		if err := m.Discard("a"); err != nil {
			t.Fatal(err)
		}
		if len(m.Insecure()) != 0 {
			t.Error("alert state kept after Discard")
		}
	})
	t.Run("credentials replaced by a symlink", func(t *testing.T) {
		m, _, root, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "t")
		mustWrite(t, target, credV2, 0o600)
		p := filepath.Join(run, "a", "config", CredentialsFile)
		_ = os.Remove(p)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		if err := m.Remove("a"); !errors.Is(err, ErrInsecure) {
			t.Fatalf("Remove = %v", err)
		}
		if _, err := os.Lstat(p); err != nil {
			t.Error("run copy deleted")
		}
		if mustRead(t, target) != credV2 {
			t.Error("followed the link")
		}
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
			t.Error("source changed")
		}
		if err := m.Discard("a"); err != nil {
			t.Fatal(err)
		}
		if mustRead(t, target) != credV2 {
			t.Error("Discard followed the link")
		}
	})
	t.Run("profile insecure, token stored", func(t *testing.T) {
		m, _, root, run := newMat(t)
		if _, err := m.Prepare(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
		_ = os.Chmod(filepath.Join(run, "a", "config", ProfileFile), 0o666)
		if err := m.Remove("a"); !errors.Is(err, ErrInsecure) {
			t.Fatalf("Remove = %v", err)
		}
		if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
			t.Error("token not stored")
		}
		if _, err := os.Lstat(filepath.Join(run, "a")); err != nil {
			t.Error("run dir deleted")
		}
	})
	t.Run("symlinked account dir is not deleted blindly", func(t *testing.T) {
		m, _, _, run := newMat(t)
		mustMkdir(t, run, 0o700)
		other := t.TempDir()
		if err := os.Symlink(other, filepath.Join(run, "a")); err != nil {
			t.Fatal(err)
		}
		if err := m.Remove("a"); !errors.Is(err, ErrInsecure) {
			t.Errorf("Remove = %v", err)
		}
		if err := m.Discard("a"); err != nil {
			t.Errorf("Discard = %v", err)
		}
		if _, err := os.Lstat(other); err != nil {
			t.Error("Discard followed the link")
		}
	})
}

func TestSyncRefusesInsecureRunFiles(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"mode 0644": func(t *testing.T, dir string) { _ = os.Chmod(filepath.Join(dir, CredentialsFile), 0o644) },
		"symlink": func(t *testing.T, dir string) {
			p := filepath.Join(dir, CredentialsFile)
			target := filepath.Join(t.TempDir(), "t")
			mustWrite(t, target, credV2, 0o600)
			_ = os.Remove(p)
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, dir string) {
			p := filepath.Join(dir, ProfileFile)
			_ = os.Remove(p)
			mustMkdir(t, p, 0o700)
		},
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			m, _, root, run := newMat(t)
			if _, err := m.Prepare(ctx, "a"); err != nil {
				t.Fatal(err)
			}
			mod(t, filepath.Join(run, "a", "config"))
			if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrInsecure) {
				t.Fatalf("err = %v", err)
			}
			if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV1 {
				t.Error("source written")
			}
		})
	}
}

func TestSyncForeignOwnerAndBadDirs(t *testing.T) {
	m, _, _, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	old := euid
	euid = func() int { return old() + 1 }
	_, err := m.Sync(ctx, "a")
	euid = old
	if !errors.Is(err, ErrInsecure) {
		t.Errorf("foreign owner: %v", err)
	}
	_ = os.Chmod(filepath.Join(run, "a"), 0o755)
	if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Errorf("loose account dir: %v", err)
	}
	_ = os.Chmod(filepath.Join(run, "a"), 0o700)
	_ = os.Chmod(run, 0o755)
	if _, err := m.Sync(ctx, "a"); !errors.Is(err, ErrInsecure) {
		t.Errorf("loose run dir: %v", err)
	}
	if _, err := m.Sync(ctx, "A"); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad name: %v", err)
	}
	if err := m.Remove("A"); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad name: %v", err)
	}
	if err := m.Discard("A"); !errors.Is(err, ErrBadAccount) {
		t.Errorf("bad name: %v", err)
	}
}

func TestSyncNothingPrepared(t *testing.T) {
	m, _, _, _ := newMat(t)
	if changed, err := m.Sync(ctx, "a"); err != nil || changed {
		t.Errorf("no run dir: %v %v", changed, err)
	}
	if err := m.Remove("a"); err != nil {
		t.Errorf("remove with no run dir: %v", err)
	}
	if err := m.Discard("a"); err != nil {
		t.Errorf("discard with no run dir: %v", err)
	}
	mustMkdir(t, m.runDir(), 0o700)
	if changed, err := m.Sync(ctx, "a"); err != nil || changed {
		t.Errorf("no account dir: %v %v", changed, err)
	}
	if err := m.Remove("a"); err != nil {
		t.Errorf("remove of nothing: %v", err)
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.Sync(c, "a"); err == nil {
		t.Error("cancelled ctx")
	}
}

func TestSyncCreatesMissingSourceAccount(t *testing.T) {
	m, _, root, run := newMat(t)
	mustMkdir(t, filepath.Join(run, "n", "config"), 0o700)
	mustWrite(t, filepath.Join(run, "n", "config", CredentialsFile), credV2, 0o600)
	changed, err := m.Sync(ctx, "n")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if mustRead(t, filepath.Join(root, "n", CredentialsFile)) != credV2 {
		t.Error("not stored")
	}
}

type failingSource struct {
	Source
	loadErr, storeErr error
}

func (f failingSource) Load(c context.Context, a string) (Files, error) {
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.Source.Load(c, a)
}

func (f failingSource) Store(c context.Context, a string, fl Files) error {
	if f.storeErr != nil {
		return f.storeErr
	}
	return f.Source.Store(c, a, fl)
}

func TestSourceErrorsPropagate(t *testing.T) {
	m, src, _, run := newMat(t)
	if _, err := m.Prepare(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	m.Source = failingSource{Source: src, storeErr: boom}
	mustWrite(t, filepath.Join(run, "a", "config", CredentialsFile), credV2, 0o600)
	if _, err := m.Sync(ctx, "a"); !errors.Is(err, boom) {
		t.Errorf("sync store: %v", err)
	}
	if _, err := m.Prepare(ctx, "a"); !errors.Is(err, boom) {
		t.Errorf("prepare store: %v", err)
	}
	m.Source = failingSource{Source: src, loadErr: boom}
	if _, err := m.Sync(ctx, "a"); !errors.Is(err, boom) {
		t.Errorf("sync load: %v", err)
	}
	if _, err := m.Prepare(ctx, "a"); !errors.Is(err, boom) {
		t.Errorf("prepare load: %v", err)
	}
}

type badSource struct{ Source }

func (badSource) Load(context.Context, string) (Files, error) {
	return Files{CredentialsFile: []byte("not json " + secret)}, nil
}

func TestPrepareRejectsInvalidSource(t *testing.T) {
	m, src, _, _ := newMat(t)
	m.Source = badSource{Source: src}
	_, err := m.Prepare(ctx, "a")
	if !errors.Is(err, ErrBadFile) {
		t.Fatalf("err = %v", err)
	}
	noLeak(t, err)
}

func TestConcurrentPrepareSync(t *testing.T) {
	m, _, root, run := newMat(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := m.Prepare(ctx, "a"); err != nil {
					t.Errorf("prepare: %v", err)
					return
				}
				if i == 0 && j == 5 {
					replace(t, filepath.Join(run, "a", "config"), CredentialsFile, credV2)
				}
				if _, err := m.Sync(ctx, "a"); err != nil {
					t.Errorf("sync: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	if mustRead(t, filepath.Join(root, "a", CredentialsFile)) != credV2 {
		t.Error("refresh not in the source")
	}
	if mustRead(t, filepath.Join(run, "a", "config", CredentialsFile)) != credV2 {
		t.Error("run dir lost the refresh")
	}
}

func TestFsutilErrors(t *testing.T) {
	d := t.TempDir()
	r, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustMkdir(t, filepath.Join(d, "dest"), 0o700)
	mustWrite(t, filepath.Join(d, "dest", "keep"), "x", 0o600)
	// rename onto a non-empty directory fails; the temp file must be cleaned up
	if err := writeIn(r, "dest", []byte("{}")); err == nil {
		t.Error("rename onto a directory succeeded")
	}
	ents, _ := os.ReadDir(d)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			t.Errorf("temp left: %s", e.Name())
		}
	}
	// a name that would leave the root is refused by os.Root
	if err := writeIn(r, "../escape", []byte("{}")); err == nil {
		t.Error("write outside the root succeeded")
	}
	f := filepath.Join(d, "f")
	mustWrite(t, f, "x", 0o600)
	if _, err := openBase(filepath.Join(f, "sub"), true); err == nil {
		t.Error("mkdir below a file succeeded")
	}
	if _, err := openBase(f, false); err == nil {
		t.Error("file as base dir accepted")
	}
	if _, err := openChild(r, d, "f", false); !errors.Is(err, ErrInsecure) {
		t.Errorf("file as child dir: %v", err)
	}
	if _, err := openBase(filepath.Join(d, "nope"), false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing base: %v", err)
	}
	if _, err := readIn(r, d, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
}
