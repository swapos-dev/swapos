//go:build linux

package firstboot

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testToken = "sk-test-ACCESS-TOKEN-0123456789"
	testKey   = "tskey-auth-kTESTKEY123-SECRETPART456789"
)

func loginJSON() string {
	return `{"claudeAiOauth":{"accessToken":"` + testToken + `","refreshToken":"sk-test-REFRESH-9876543210","expiresAt":1900000000000}}`
}

func newWizard(t *testing.T, input string) (*wizard, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	s := testSystem(t)
	s.secretDir = t.TempDir()
	return &wizard{s: s, in: bufio.NewReader(strings.NewReader(input)), out: &out}, &out
}

// fakeEcho counts the switches of the terminal echo.
type fakeEcho struct{ off, restored int }

func (f *fakeEcho) fn() echoOffFunc {
	return func() (func(), bool, error) {
		f.off++
		return func() { f.restored++ }, true, nil
	}
}

func notContains(t *testing.T, what, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Errorf("%s contains a secret: %q", what, text)
		}
	}
}

func TestValidateLoginServer(t *testing.T) {
	good := map[string]string{
		"https://hs.example.org":           "https://hs.example.org",
		"https://hs.example.org:8443/":     "https://hs.example.org:8443/",
		"https://hs.example.org/headscale": "https://hs.example.org/headscale",
	}
	for in, want := range good {
		if got, err := ValidateLoginServer(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	bad := []string{
		"", "http://hs.example.org", "hs.example.org", "ftp://hs.example.org", "https://", "https:///x",
		"https://user:pw@hs.example.org", "https://user@hs.example.org", "https://hs.example.org?x=1",
		"https://hs.example.org#frag", "https://hs.example.org/ x", "https://hs.example.org\n",
		"https://hs.example.org:0", "https://hs.example.org:70000", "https://hs.example.org:abc",
		"HTTPS:hs.example.org", "https://hs.exämple.org", "https://" + strings.Repeat("a", 300),
		"https://hs.example.org/--auth-key=x y",
	}
	for _, in := range bad {
		if got, err := ValidateLoginServer(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestValidateAuthKey(t *testing.T) {
	for _, k := range []string{testKey, strings.Repeat("a", 48), "abcdefgh"} {
		if err := ValidateAuthKey(k); err != nil {
			t.Errorf("%q: %v", k, err)
		}
	}
	for _, k := range []string{"", "short", "has space in it", "key\nline", "key;rm -rf", "key\x00zero",
		"file:/etc/shadow", strings.Repeat("a", 257), "ключ-ключ-ключ"} {
		err := ValidateAuthKey(k)
		if err == nil {
			t.Errorf("%q accepted", k)
		} else if len(k) > 4 && strings.Contains(err.Error(), k) {
			t.Errorf("the error repeats the key: %v", err)
		}
	}
}

func TestStepsList(t *testing.T) {
	w, _ := newWizard(t, "")
	var titles []string
	for _, st := range w.steps() {
		titles = append(titles, st.title)
	}
	got := strings.Join(titles, "|")
	if !strings.Contains(got, "Agent account login") || !strings.HasSuffix(got, "Private network (optional)") {
		t.Errorf("steps: %s", got)
	}
}

// --- Step D -----------------------------------------------------------------

func writeLogin(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAgentFromPath(t *testing.T) {
	p := writeLogin(t, loginJSON())
	w, out := newWizard(t, "main\n"+p+"\ny\n")
	if err := w.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(w.s.dataDir, "accounts", "main")
	fi, err := os.Stat(filepath.Join(dir, ".credentials.json"))
	if err != nil {
		t.Fatalf("not stored: %v\n%s", err, out)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if di, _ := os.Stat(dir); di.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v", di.Mode())
	}
	got, _ := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if string(got) != loginJSON() {
		t.Error("the stored content differs")
	}
	notContains(t, "output", out.String(), testToken, "REFRESH")
	for _, want := range []string{"accounts.yaml", "name: main", "ADR-0016", "Restart swaposd", "Not solved yet"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestAgentPasteHidesInput(t *testing.T) {
	// A pretty printed paste, and an answer behind it that must stay unread.
	pretty := "{\n \"claudeAiOauth\": {\n  \"accessToken\": \"" + testToken + "\"\n }\n}\n"
	w, out := newWizard(t, "main\n-\n"+pretty+"y\nNEXT-ANSWER\n")
	echo := &fakeEcho{}
	w.echoOff = echo.fn()
	if err := w.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if echo.off != 1 || echo.restored != 1 {
		t.Errorf("echo off %d, restored %d", echo.off, echo.restored)
	}
	if _, err := os.Stat(filepath.Join(w.s.dataDir, "accounts", "main", ".credentials.json")); err != nil {
		t.Fatalf("not stored: %v\n%s", err, out)
	}
	if line, _, _, _ := w.readRaw(); line != "NEXT-ANSWER" {
		t.Errorf("the next answer was eaten: %q", line)
	}
	notContains(t, "output", out.String(), testToken)
}

func TestAgentPasteFailureIsFatal(t *testing.T) {
	for name, input := range map[string]string{
		"not json":  "main\n-\nhello " + testToken + "\n",
		"truncated": "main\n-\n{\"claudeAiOauth\": {\"accessToken\": \"" + testToken + "\"\n",
		"too long":  "main\n-\n{\"a\": \"" + strings.Repeat("x", maxLoginBytes) + "\n",
	} {
		w, out := newWizard(t, input)
		err := w.agentStep(context.Background())
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		notContains(t, name+" error", err.Error(), testToken)
		notContains(t, name+" output", out.String(), testToken)
		if _, err := os.Stat(filepath.Join(w.s.dataDir, "accounts")); err == nil {
			t.Errorf("%s: something was stored", name)
		}
	}
}

func TestAgentRefusesBadInput(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(writeLogin(t, loginJSON()), link); err != nil {
		t.Fatal(err)
	}
	noToken := writeLogin(t, `{"claudeAiOauth":{"accessToken":""},"note":"`+testToken+`"}`)
	tooBig := writeLogin(t, `{"x":"`+strings.Repeat("a", maxLoginBytes)+`"}`)
	for name, path := range map[string]string{
		"relative":  "creds.json",
		"symlink":   link,
		"directory": dir,
		"missing":   filepath.Join(dir, "nope"),
		"no token":  noToken,
		"too big":   tooBig,
	} {
		w, out := newWizard(t, "main\n"+path+"\n")
		if err := w.agentStep(context.Background()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(out.String(), "Not stored") {
			t.Errorf("%s: %s", name, out)
		}
		notContains(t, name, out.String(), testToken)
		if _, err := os.Stat(filepath.Join(w.s.dataDir, "accounts", "main", ".credentials.json")); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	// Names the daemon would refuse.
	for _, name := range []string{"Main", "../x", "a b", "-x", strings.Repeat("a", 33)} {
		w, _ := newWizard(t, name+"\n"+name+"\n"+name+"\n")
		if err := w.agentStep(context.Background()); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	// Skips.
	for _, input := range []string{"", "\n", "main\n\n", "main\n-\n\n"} {
		w, _ := newWizard(t, input)
		if err := w.agentStep(context.Background()); err != nil {
			t.Errorf("%q: %v", input, err)
		}
	}
}

func TestAgentReplaceAsksFirst(t *testing.T) {
	p := writeLogin(t, loginJSON())
	w, _ := newWizard(t, "main\n"+p+"\ny\n")
	if err := w.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	other := writeLogin(t, strings.ReplaceAll(loginJSON(), testToken, "sk-test-OTHER-TOKEN-1111111111"))
	w2 := &wizard{s: w.s, in: bufio.NewReader(strings.NewReader("main\n\n")), out: &bytes.Buffer{}}
	if err := w2.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(w.s.dataDir, "accounts", "main", ".credentials.json"))
	if string(got) != loginJSON() {
		t.Error("replaced without a yes")
	}
	w3 := &wizard{s: w.s, in: bufio.NewReader(strings.NewReader("main\ny\n" + other + "\ny\n")), out: &bytes.Buffer{}}
	if err := w3.agentStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(w.s.dataDir, "accounts", "main", ".credentials.json"))
	if !strings.Contains(string(got), "OTHER-TOKEN") {
		t.Error("not replaced after a yes")
	}
}

// --- Step E -----------------------------------------------------------------

// upRecorder is a fake "tailscale up". It looks at the key file while it runs.
type upRecorder struct {
	t        *testing.T
	argv     []string
	filePath string
	mode     os.FileMode
	content  string
	output   string
	exit     int
	err      error
	calls    int
}

func (u *upRecorder) run(_ context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
	u.calls++
	u.argv = argv
	if stdin != nil {
		u.t.Error("the key was given on standard input")
	}
	for _, a := range argv {
		if v, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
			u.filePath = v
			if fi, err := os.Stat(v); err == nil {
				u.mode = fi.Mode().Perm()
				b, _ := os.ReadFile(v)
				u.content = string(b)
			}
		}
	}
	return []byte(u.output), u.exit, u.err
}

func tailnetWizard(t *testing.T, input string, u *upRecorder) (*wizard, *bytes.Buffer) {
	w, out := newWizard(t, input)
	u.t = t
	w.s.run = u.run
	return w, out
}

func TestTailnetKeyNeverInArgvLogOrFiles(t *testing.T) {
	u := &upRecorder{}
	w, out := tailnetWizard(t, "y\nhttps://hs.example.org\n"+testKey+"\n", u)
	echo := &fakeEcho{}
	w.echoOff = echo.fn()
	if err := w.tailnetStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u.calls != 1 || echo.off != 1 || echo.restored != 1 {
		t.Fatalf("calls %d, echo %d/%d", u.calls, echo.off, echo.restored)
	}
	want := []string{toolTailscale, "up", "--auth-key=file:" + u.filePath, "--timeout=45s", "--login-server=https://hs.example.org"}
	if strings.Join(u.argv, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv %q", u.argv)
	}
	notContains(t, "argv", strings.Join(u.argv, " "), testKey, "SECRETPART")
	notContains(t, "output", out.String(), testKey, "SECRETPART")
	if u.mode != 0o600 || u.content != testKey {
		t.Errorf("key file: mode %v, content ok %v", u.mode, u.content == testKey)
	}
	if filepath.Dir(u.filePath) != w.s.secretDir {
		t.Errorf("key file in %s", u.filePath)
	}
	if _, err := os.Stat(u.filePath); !errors.Is(err, os.ErrNotExist) {
		t.Error("the key file was not deleted")
	}
	if left, _ := os.ReadDir(w.s.secretDir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if !strings.Contains(out.String(), "Joined") {
		t.Errorf("no success message: %s", out)
	}
}

func TestTailnetDefaultServerAndPipedKey(t *testing.T) {
	u := &upRecorder{}
	w, _ := tailnetWizard(t, "y\n\n"+testKey+"\n", u) // no echo switch: stdin is a pipe
	if err := w.tailnetStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, a := range u.argv {
		if strings.HasPrefix(a, "--login-server") {
			t.Errorf("unexpected %q", a)
		}
	}
}

func TestTailnetFailureNeverShowsKey(t *testing.T) {
	cases := map[string]*upRecorder{
		"output": {output: "backend error: invalid key " + testKey + " for node", exit: 1},
		"error":  {err: errors.New("start: failed with " + testKey), exit: -1},
	}
	for name, u := range cases {
		w, out := tailnetWizard(t, "y\n\n"+testKey+"\n", u)
		err := w.tailnetStep(context.Background())
		text := out.String()
		if err != nil {
			text += err.Error()
		}
		notContains(t, name, text, testKey, "SECRETPART")
		if !strings.Contains(out.String(), "Not joined") {
			t.Errorf("%s: %s", name, out)
		}
		if _, err := os.Stat(u.filePath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the key file stays", name)
		}
	}
}

func TestTailnetRefusals(t *testing.T) {
	// Invalid answers run nothing and do not repeat the key.
	for name, input := range map[string]string{
		"no":             "n\n",
		"empty":          "\n",
		"skip key":       "y\n\n\n",
		"bad key":        "y\n\nbad key with spaces " + testKey + "\n",
		"short key":      "y\n\nabc\n",
		"eof":            "y\n",
		"key without nl": "y\n\n" + testKey,
	} {
		u := &upRecorder{}
		w, out := tailnetWizard(t, input, u)
		_ = w.tailnetStep(context.Background())
		if u.calls != 0 {
			t.Errorf("%s: tailscale was run", name)
		}
		notContains(t, name, out.String(), testKey, "SECRETPART", "spaces")
	}
	// Three bad URLs end the step with an error that has no key in it.
	u := &upRecorder{}
	w, out := tailnetWizard(t, "y\nhttp://a.example\nftp://b\nhttps://u:p@c.example\n"+testKey+"\n", u)
	err := w.tailnetStep(context.Background())
	if err == nil || u.calls != 0 {
		t.Errorf("err %v, calls %d", err, u.calls)
	}
	notContains(t, "output", out.String(), testKey)
}

func TestTailnetKeyFileDirChecked(t *testing.T) {
	u := &upRecorder{}
	w, out := tailnetWizard(t, "y\n\n"+testKey+"\n", u)
	if err := os.Chmod(w.s.secretDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := w.tailnetStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u.calls != 0 || !strings.Contains(out.String(), "Not joined") {
		t.Errorf("a writable key directory was used: %s", out)
	}
	notContains(t, "output", out.String(), testKey)
}

func TestEchoOffFailureReadsNothing(t *testing.T) {
	u := &upRecorder{}
	w, out := tailnetWizard(t, "y\n\n"+testKey+"\n", u)
	w.echoOff = func() (func(), bool, error) { return nil, true, errors.New("ioctl") }
	if err := w.tailnetStep(context.Background()); err == nil {
		t.Error("no error")
	}
	if u.calls != 0 {
		t.Error("tailscale was run")
	}
	notContains(t, "output", out.String(), testKey)
}
