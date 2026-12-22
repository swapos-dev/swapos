//go:build linux

package firstboot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// --- terminal: M1, M2, L3 ----------------------------------------------------

type fakeTerm struct {
	mu      sync.Mutex
	events  []string
	getErr  error
	quietEr error
	sigs    chan os.Signal
	exits   chan int
	puts    int
	lflag   uint32
}

func (f *fakeTerm) add(e string) { f.mu.Lock(); f.events = append(f.events, e); f.mu.Unlock() }

func (f *fakeTerm) fn() echoOffFunc {
	f.exits = make(chan int, 1)
	return newEchoOff(termOps{
		get: func() (*unix.Termios, error) {
			f.add("get")
			if f.getErr != nil {
				return nil, f.getErr
			}
			return &unix.Termios{Lflag: unix.ECHO | unix.ICANON}, nil
		},
		quiet: func(t *unix.Termios) error {
			f.add("quiet")
			f.lflag = t.Lflag
			return f.quietEr
		},
		put: func(t *unix.Termios) error {
			f.add("put")
			f.mu.Lock()
			f.puts++
			f.mu.Unlock()
			if t.Lflag&unix.ECHO == 0 {
				return errors.New("restored without echo")
			}
			return nil
		},
	}, sigHooks{
		notify: func(c chan<- os.Signal, sig ...os.Signal) {
			f.add("notify")
			f.sigs = make(chan os.Signal, 1)
			go func() {
				for s := range f.sigs {
					c <- s
				}
			}()
			if len(sig) != len(ttySignals) {
				f.add("wrong signal set")
			}
		},
		stop: func(chan<- os.Signal) { f.add("stop") },
		exit: func(code int) { f.exits <- code },
	})
}

func TestEchoOffNotATerminalOnlyForENOTTYAndEINVAL(t *testing.T) {
	for _, e := range []error{unix.ENOTTY, unix.EINVAL} {
		f := &fakeTerm{getErr: e}
		restore, tty, err := f.fn()()
		if err != nil || tty {
			t.Errorf("%v: tty %v err %v", e, tty, err)
		}
		restore()
	}
	for _, e := range []error{unix.EIO, unix.EBADF, unix.EINTR, errors.New("other")} {
		f := &fakeTerm{getErr: e}
		if _, tty, err := f.fn()(); err == nil || !tty {
			t.Errorf("%v: tty %v err %v", e, tty, err)
		}
	}
}

func TestWithEchoOffRefusesOnUnknownError(t *testing.T) {
	f := &fakeTerm{getErr: unix.EIO}
	w, out := newWizard(t, "secret-line\n")
	w.echoOff = f.fn()
	read := false
	err := w.withEchoOff(func() error { read = true; return nil })
	if err == nil || read {
		t.Errorf("err %v, read %v", err, read)
	}
	notContains(t, "output", out.String(), "secret-line")
}

func TestEchoOffListensBeforeSwitchingAndRestores(t *testing.T) {
	f := &fakeTerm{}
	restore, tty, err := f.fn()()
	if err != nil || !tty {
		t.Fatalf("tty %v err %v", tty, err)
	}
	if got := strings.Join(f.events, ","); got != "get,notify,quiet" {
		t.Errorf("order %s", got)
	}
	if f.lflag&unix.ECHO != 0 || f.lflag&unix.ICANON == 0 {
		t.Errorf("lflag %x", f.lflag)
	}
	restore()
	if got := strings.Join(f.events, ","); got != "get,notify,quiet,stop,put" || f.puts != 1 {
		t.Errorf("order %s", got)
	}
}

func TestEchoOffSwitchFailureRestoresAndRefuses(t *testing.T) {
	f := &fakeTerm{quietEr: unix.EIO}
	if _, _, err := f.fn()(); err == nil {
		t.Fatal("no error")
	}
	if got := strings.Join(f.events, ","); got != "get,notify,quiet,stop,put" {
		t.Errorf("order %s", got)
	}
}

func TestEchoRestoredOnEverySignal(t *testing.T) {
	for _, sig := range ttySignals {
		f := &fakeTerm{}
		if _, _, err := f.fn()(); err != nil {
			t.Fatal(err)
		}
		f.sigs <- sig
		select {
		case code := <-f.exits:
			if want := 128 + int(sig.(syscall.Signal)); code != want {
				t.Errorf("%v: exit %d, want %d", sig, code, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: no exit", sig)
		}
		if f.puts != 1 {
			t.Errorf("%v: terminal restored %d times", sig, f.puts)
		}
	}
	for _, want := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTSTP} {
		found := false
		for _, s := range ttySignals {
			found = found || s == want
		}
		if !found {
			t.Errorf("%v not handled", want)
		}
	}
}

func TestHiddenReadSaysWhenToPaste(t *testing.T) {
	w, out := newWizard(t, "")
	w.echoOff = (&fakeEcho{}).fn()
	_ = w.withEchoOff(func() error {
		if !strings.Contains(out.String(), "Paste only after this line") {
			t.Errorf("no hint before the read: %q", out)
		}
		return nil
	})
}

func TestLoginTypedAtPathPromptStopsWizard(t *testing.T) {
	pretty := "{\n \"claudeAiOauth\": {\n  \"accessToken\": \"" + testToken + "\"\n }\n}\n"
	first, rest, _ := strings.Cut(pretty, "\n")
	w, out := newWizard(t, "main\n"+first+"\n"+rest+"NEXT\n")
	err := w.agentStep(context.Background())
	if !errors.Is(err, errLoginTyped) {
		t.Fatalf("err %v", err)
	}
	notContains(t, "output", out.String()+err.Error(), testToken, "accessToken")
	if line, _, _, _ := w.readRaw(); line != "NEXT" {
		t.Errorf("the rest of the JSON was not read away: %q", line)
	}
	if _, err := os.Stat(filepath.Join(w.s.dataDir, "accounts")); err == nil {
		t.Error("something was stored")
	}
}

// --- login file: L1, L2 -------------------------------------------------------

func TestLoginFileTrust(t *testing.T) {
	good := writeLogin(t, loginJSON())
	w, _ := newWizard(t, "")
	if _, err := w.s.readLoginFile(good); err != nil {
		t.Fatalf("a good file: %v", err)
	}
	base := t.TempDir()
	mk := func(rel string, mode os.FileMode) string {
		p := filepath.Join(base, rel)
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, []byte(loginJSON()), 0o600))
		must(t, os.Chmod(p, mode))
		return p
	}
	gw := mk("gw.json", 0o620)
	ow := mk("ow.json", 0o602)
	ro := mk("ro.json", 0o644) // readable by others is not a write bit
	open := filepath.Join(base, "open")
	must(t, os.Mkdir(open, 0o700))
	must(t, os.Chmod(open, 0o770))
	inOpen := filepath.Join(open, "c.json")
	must(t, os.WriteFile(inOpen, []byte(loginJSON()), 0o600))
	realDir := filepath.Join(base, "real")
	must(t, os.Mkdir(realDir, 0o700))
	must(t, os.WriteFile(filepath.Join(realDir, "c.json"), []byte(loginJSON()), 0o600))
	linkDir := filepath.Join(base, "linkdir")
	must(t, os.Symlink(realDir, linkDir))
	linkFile := filepath.Join(base, "linkfile")
	must(t, os.Symlink(good, linkFile))
	fifo := filepath.Join(base, "fifo")
	must(t, syscall.Mkfifo(fifo, 0o600))
	sticky := filepath.Join(base, "sticky")
	must(t, os.Mkdir(sticky, 0o700))
	must(t, os.Chmod(sticky, 0o777|os.ModeSticky))
	inSticky := filepath.Join(sticky, "c.json")
	must(t, os.WriteFile(inSticky, []byte(loginJSON()), 0o600))

	for name, c := range map[string]struct {
		path string
		ok   bool
	}{
		"group writable file":      {gw, false},
		"other writable file":      {ow, false},
		"readable by others":       {ro, true},
		"group writable directory": {inOpen, false},
		"symlinked directory":      {filepath.Join(linkDir, "c.json"), false},
		"symlinked file":           {linkFile, false},
		"fifo":                     {fifo, false},
		"dotdot":                   {realDir + "/../real/c.json", false},
		"double slash":             {realDir + "//c.json", false},
		"relative":                 {"c.json", false},
		"sticky directory":         {inSticky, true},
	} {
		data, err := w.s.readLoginFile(c.path)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v", name, err)
		}
		if err != nil {
			notContains(t, name, err.Error(), testToken)
		} else if string(data) != loginJSON() {
			t.Errorf("%s: wrong content", name)
		}
	}
}

func TestLoginFileOwner(t *testing.T) {
	a := newApplyWorld(t)
	p := writeLogin(t, loginJSON())
	real := a.s.fileOwner
	a.s.fileOwner = func(fi fs.FileInfo) (int, bool) {
		if fi.Name() == filepath.Base(p) {
			return 4242, true
		}
		return real(fi)
	}
	if _, err := a.s.readLoginFile(p); err == nil || !strings.Contains(err.Error(), "neither root nor the admin") {
		t.Fatalf("a foreign owner was accepted: %v", err)
	}
	// The same uid is accepted once it is the saved admin.
	a.addUser(t, "adm", 4242, 4242, filepath.Join(a.s.homeBase, "adm"), "*")
	a.configure(t, "adm")
	if _, err := a.s.readLoginFile(p); err != nil {
		t.Errorf("the admin's file: %v", err)
	}
	// A foreign owner of a directory on the path.
	dir := filepath.Dir(p)
	a.s.fileOwner = func(fi fs.FileInfo) (int, bool) {
		if fi.IsDir() && fi.Name() == filepath.Base(dir) {
			return 31337, true
		}
		return real(fi)
	}
	if _, err := a.s.readLoginFile(p); err == nil {
		t.Error("a directory of a foreign owner was accepted")
	}
}

func TestLoginSummaryAndConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	future := `{"claudeAiOauth":{"accessToken":"` + testToken + `","subscriptionType":"max","expiresAt":1900000000000}}`
	sum, ok := summarizeLogin([]byte(future), now)
	if !ok || !strings.Contains(sum, "subscription type: max") || !strings.Contains(sum, "2030-03-17 17:46 UTC (in the future)") {
		t.Errorf("%v %q", ok, sum)
	}
	notContains(t, "summary", sum, testToken, "accessToken")
	past := `{"claudeAiOauth":{"accessToken":"` + testToken + `","expiresAt":1700000000000,"subscriptionType":"max\nFAKE LINE"}}`
	sum, _ = summarizeLogin([]byte(past), now)
	if !strings.Contains(sum, "already past") || !strings.Contains(sum, "subscription type: not stated") || strings.Contains(sum, "FAKE") {
		t.Errorf("%q", sum)
	}
	sum, _ = summarizeLogin([]byte(`{"claudeAiOauth":{"accessToken":"`+testToken+`","expiresAt":1e30}}`), now)
	if !strings.Contains(sum, "unreadable") {
		t.Errorf("%q", sum)
	}
	if _, ok := summarizeLogin([]byte(`{"claudeAiOauth":{"accessToken":""}}`), now); ok {
		t.Error("an empty token has a summary")
	}

	// The wizard shows it and stores only after a yes.
	for answer, stored := range map[string]bool{"y\n": true, "\n": false, "n\n": false, "yes please\n": false} {
		w, out := newWizard(t, "main\n"+writeLogin(t, future)+"\n"+answer)
		if err := w.agentStep(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(filepath.Join(w.s.dataDir, "accounts", "main", ".credentials.json"))
		if (err == nil) != stored {
			t.Errorf("answer %q: stored %v", answer, err == nil)
		}
		if !strings.Contains(out.String(), "subscription type: max") {
			t.Errorf("no summary: %s", out)
		}
		notContains(t, "output", out.String(), testToken)
	}
}

// --- key file: M2, L6 ---------------------------------------------------------

func TestStaleKeyFilesRemoved(t *testing.T) {
	u := &upRecorder{}
	w, _ := tailnetWizard(t, "y\n\n"+testKey+"\n", u)
	dir := w.s.secretDir
	stale := filepath.Join(dir, keyFilePrefix+"old")
	other := filepath.Join(dir, "unrelated")
	foreign := filepath.Join(dir, keyFilePrefix+"foreign")
	target := filepath.Join(t.TempDir(), "target")
	link := filepath.Join(dir, keyFilePrefix+"link")
	for _, p := range []string{stale, other, foreign, target} {
		must(t, os.WriteFile(p, []byte("x"), 0o600))
	}
	must(t, os.Symlink(target, link))
	real := w.s.fileOwner
	w.s.fileOwner = func(fi fs.FileInfo) (int, bool) {
		if fi.Name() == filepath.Base(foreign) {
			return 31337, true
		}
		return real(fi)
	}
	if err := w.tailnetStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	gone := func(p string) bool { _, err := os.Lstat(p); return errors.Is(err, fs.ErrNotExist) }
	if !gone(stale) {
		t.Error("the stale key file stays")
	}
	for name, p := range map[string]string{"unrelated": other, "foreign owner": foreign, "symlink": link, "link target": target} {
		if gone(p) {
			t.Errorf("%s was removed", name)
		}
	}
}

func TestSignalDuringTailscaleRemovesKeyFile(t *testing.T) {
	u := &upRecorder{}
	w, out := tailnetWizard(t, "y\n\n"+testKey+"\n", u)
	var path string
	w.s.run = func(ctx context.Context, _ []byte, argv ...string) ([]byte, int, error) {
		for _, a := range argv {
			if v, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
				path = v
			}
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("no key file while running: %v", err)
		}
		// A hangup of the terminal while tailscale runs.
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
			return nil, -1, errors.New("tailscale: " + ctx.Err().Error())
		case <-time.After(10 * time.Second):
			t.Error("the signal did not cancel the command")
			return nil, 0, nil
		}
	}
	if err := w.tailnetStep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if path == "" {
		t.Fatal("tailscale did not run")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the key file stays after the signal")
	}
	if !strings.Contains(out.String(), "Not joined") {
		t.Errorf("%s", out)
	}
	notContains(t, "output", out.String(), testKey)
}

func TestRedactShape(t *testing.T) {
	got := redact("a\x1b[31mred\x00\r\nline\a "+testKey+" \xff\xfe end", testKey)
	if strings.ContainsAny(got, "\x1b\x00\r\n\a") || strings.Contains(got, testKey) || !utf8.ValidString(got) {
		t.Errorf("%q", got)
	}
	long := strings.Repeat("é", 500) // two bytes each: a cut at 400 is on a boundary, at 401 would not be
	for _, pad := range []string{"", "x"} {
		got := redact(pad+long, testKey)
		if !utf8.ValidString(got) || len(got) > maxToolOutput+3 || !strings.HasSuffix(got, "...") {
			t.Errorf("pad %q: valid %v, len %d", pad, utf8.ValidString(got), len(got))
		}
	}
	// A key cut in half by the limit is not shown either: it is replaced first.
	got = redact(strings.Repeat("a", maxToolOutput-5)+testKey, testKey)
	notContains(t, "redact", got, testKey, "SECRETPART", "tskey")
}
