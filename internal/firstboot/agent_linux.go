package firstboot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/swapos-dev/swapos/internal/account/creds"
)

// credentialsDirName is below the data volume: swaposd's default credentials_dir
// is /var/lib/swapos/accounts (docs/swaposd.md), so the daemon finds what the
// wizard stores without any setting.
const credentialsDirName = "accounts"

// maxLoginBytes is the size cap of .credentials.json in internal/account/creds.
const maxLoginBytes = 64 << 10

var subscriptionRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var errLoginTyped = errors.New("a login was typed where a path is asked; the wizard stops here")

func (s *system) credentialsSource() *creds.FileSource {
	return &creds.FileSource{Dir: filepath.Join(s.dataDir, credentialsDirName)}
}

// withEchoOff runs fn with terminal echo off when the input is a terminal. If
// echo cannot be switched off, or it is not known whether the input is a
// terminal, nothing is read.
func (w *wizard) withEchoOff(fn func() error) error {
	if w.echoOff == nil {
		return fn()
	}
	restore, tty, err := w.echoOff()
	if err != nil {
		return errors.New("cannot switch off the terminal echo, so nothing is read")
	}
	if !tty {
		return fn()
	}
	defer restore()
	// Typeahead was discarded when echo went off; what comes after this line is
	// read as the secret.
	w.say("Input is hidden. Paste only after this line.")
	err = fn()
	w.say("")
	return err
}

// --- Step D -----------------------------------------------------------------

// agentStep stores an existing Claude Code login for a named account in the
// credential source of swaposd. It saves nothing in /etc.
func (w *wizard) agentStep(ctx context.Context) error {
	name, err := w.askAccountName()
	if err != nil || name == "" {
		return err
	}
	src := w.s.credentialsSource()
	switch files, err := src.Load(ctx, name); {
	case err == nil && files[creds.CredentialsFile] != nil:
		w.say("Account %q already has a stored login.", name)
		answer, _, err := w.ask("Replace it? [y/N]: ")
		if err != nil {
			return err
		}
		if answer != "y" && answer != "Y" {
			w.say("Kept.")
			return nil
		}
	case err == nil || errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("cannot check the stored logins: %w", err)
	}

	w.say("The login is the file .credentials.json that Claude Code wrote after \"claude login\".\n" +
		"Give its path, or type - to paste its JSON (the input is hidden on a terminal).")
	answer, ok, err := w.ask("Path of the file, - to paste (empty to skip): ")
	if err != nil {
		return err
	}
	if !ok || answer == "" {
		w.say("Skipped.")
		return nil
	}
	if strings.HasPrefix(answer, "{") {
		// The JSON itself, typed at the wrong prompt: never repeat it, and read
		// the rest of it away so that it is not taken as answers.
		w.say("REFUSED: %v", errLoginTyped)
		_, _ = w.readJSONFrom([]byte(answer + "\n"))
		return errLoginTyped
	}
	var data []byte
	if answer == "-" {
		// A failed paste is fatal: its unread rest would be taken as answers.
		err = w.withEchoOff(func() (err error) {
			fmt.Fprint(w.out, "Paste the JSON now: ")
			data, err = w.readJSONFrom(nil)
			return
		})
		if err != nil {
			return fmt.Errorf("the pasted login was not read (%w); stopping, so that the rest of the paste is not taken as answers", err)
		}
		if data == nil {
			w.say("Skipped.")
			return nil
		}
	} else if data, err = w.s.readLoginFile(answer); err != nil {
		w.say("Not stored: %v", err)
		return nil
	}
	summary, ok := summarizeLogin(data, time.Now())
	if !ok {
		w.say("Not stored: the file has no claudeAiOauth.accessToken.")
		return nil
	}
	w.say("Login found:\n%s", summary)
	answer, _, err = w.ask(fmt.Sprintf("Store it for account %q? [y/N]: ", name))
	if err != nil {
		return err
	}
	if answer != "y" && answer != "Y" {
		w.say("Not stored.")
		return nil
	}
	if err := src.Store(ctx, name, creds.Files{creds.CredentialsFile: data}); err != nil {
		w.say("Not stored: %v", err)
		return nil
	}
	w.say("Stored the login of account %q in %s (kept across reboots, root only).",
		name, filepath.Join(w.s.dataDir, credentialsDirName, name))
	w.agentNotes(name)
	return nil
}

func (w *wizard) askAccountName() (string, error) {
	for range 3 {
		name, ok, err := w.ask("Agent account name, for example main (empty to skip): ")
		if err != nil {
			return "", err
		}
		if !ok || name == "" {
			w.say("Skipped.")
			return "", nil
		}
		if err := creds.ValidAccount(name); err != nil {
			w.say("Not usable: use 1 to 32 characters of a-z, 0-9, _ and -, starting with a letter or digit.")
			continue
		}
		return name, nil
	}
	return "", errors.New("no usable account name")
}

// agentNotes saves a minimal account policy for the account if there is none on
// the data volume, installs it for swaposd, and says what is left to do.
func (w *wizard) agentNotes(name string) {
	lines := "       accounts:\n" +
		"         - name: " + name + "\n" +
		"           kind: subscription\n"
	const restart = "Restart swaposd (doas rc-service swaposd restart): it reads the file at start.\n" +
		"swaposd runs the account pool only if /etc/swapos/accounts.yaml exists, and then the static\n" +
		"\"account:\" of swaposd.yaml must be empty."
	exists, err := w.s.saveMinimalPolicy(name)
	switch {
	case err != nil:
		w.say("The account policy was not saved: %v\n"+
			"Add the account to config/accounts.yaml on the data volume by hand (docs/accounts.md):\n%s"+restart, err, lines)
		return
	case exists:
		w.say("The account policy on the data volume (config/accounts.yaml) is kept as it is.\n"+
			"Add the account to its accounts: list if it is not there (docs/accounts.md):\n%s"+
			"After the next boot, or now in /etc/swapos/accounts.yaml:\n"+restart, lines)
		return
	}
	w.say("Saved a minimal account policy for %q in config/accounts.yaml on the data volume;\n"+
		"it is installed into /etc/swapos at every boot (docs/first-boot.md).", name)
	switch res, _, err := w.s.installSavedPolicy(context.Background()); {
	case err != nil:
		w.say("Not installed now: %v\n"+restart, err)
	case res == policyNone:
		w.say("Not installed now: the data volume is not mounted.\n" + restart)
	case res == policyKept:
		w.say("%s already exists (from user-data or by hand), so the saved policy is not installed over it.\n"+
			"The saved one is used when that file is absent at boot. List the account in the existing file:\n%s"+restart,
			w.s.accountsFile, lines)
	default:
		w.say("Installed it as %s. "+restart, w.s.accountsFile)
	}
}

// summarizeLogin describes a login without any secret: the subscription type and
// the expiry of the access token. ok is false if there is no access token.
func summarizeLogin(data []byte, now time.Time) (summary string, ok bool) {
	var v struct {
		O *struct {
			Access       *string  `json:"accessToken"`
			Subscription *string  `json:"subscriptionType"`
			Expires      *float64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &v) != nil || v.O == nil || v.O.Access == nil || *v.O.Access == "" {
		return "", false
	}
	sub := "not stated"
	if s := v.O.Subscription; s != nil && len(*s) <= 32 && subscriptionRE.MatchString(*s) {
		sub = *s
	}
	exp := "not stated"
	if e := v.O.Expires; e != nil {
		// Milliseconds since the epoch; 2000 to 2200.
		if *e >= 946684800000 && *e <= 7258118400000 {
			t := time.UnixMilli(int64(*e)).UTC()
			state := "in the future"
			if !t.After(now) {
				state = "already past; a refresh token may renew it"
			}
			exp = t.Format("2006-01-02 15:04 UTC") + " (" + state + ")"
		} else {
			exp = "unreadable"
		}
	}
	return "  subscription type: " + sub + "\n  access token expires: " + exp, true
}

// readJSONFrom reads lines until they form one JSON object, so that a pretty
// printed file works too, and never reads past it. start is what was read
// already. nil data means an empty first line. Errors never contain the input.
func (w *wizard) readJSONFrom(start []byte) ([]byte, error) {
	acc := start
	for {
		if t := bytes.TrimSpace(acc); len(t) > 0 {
			switch {
			case t[0] != '{':
				return nil, errors.New("not a JSON object")
			case json.Valid(t):
				return t, nil
			}
		}
		chunk, err := w.in.ReadSlice('\n')
		acc = append(acc, chunk...)
		if len(acc) > maxLoginBytes+2 {
			return nil, errors.New("too long for a login file")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return nil, errors.New("the input ended before the JSON was complete")
		}
		if len(bytes.TrimSpace(acc)) == 0 {
			return nil, nil
		}
	}
}

// readLoginFile reads a login file the wizard can trust to be the operator's:
// an absolute path in its canonical form, no symlink in it, every directory
// owned by root or the admin and closed to group and others (a sticky directory
// such as /tmp is fine), the file itself a regular file owned by root or the
// admin with no write bit for group or others, and at most maxLoginBytes. Errors
// never contain the content.
func (s *system) readLoginFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("the path must be absolute and without . or .. or double slashes")
	}
	admin := s.adminUID()
	dirOwner := func(uid int) bool { return uid == 0 || uid == s.ownerUID || uid == admin }
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		fi, err := os.Lstat(dir)
		if err != nil {
			return nil, fmt.Errorf("cannot look at %s: %w", dir, unwrapPathErr(err))
		}
		uid, ok := s.fileOwner(fi)
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			return nil, fmt.Errorf("%s is a symlink", dir)
		case !fi.IsDir():
			return nil, fmt.Errorf("%s is not a directory", dir)
		case !ok || !dirOwner(uid):
			return nil, fmt.Errorf("%s belongs to neither root nor the admin", dir)
		case fi.Mode()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0:
			return nil, fmt.Errorf("%s is writable by group or others", dir)
		}
		if dir == "/" || dir == "." {
			break
		}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open the file: %w", unwrapPathErr(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, errors.New("cannot look at the file")
	}
	uid, ok := s.fileOwner(fi)
	switch {
	case !fi.Mode().IsRegular():
		return nil, errors.New("not a regular file")
	case !ok || (uid != s.ownerUID && uid != admin):
		return nil, errors.New("the file belongs to neither root nor the admin")
	case fi.Mode()&0o022 != 0:
		return nil, errors.New("the file is writable by group or others")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLoginBytes+1))
	if err != nil {
		return nil, errors.New("cannot read the file")
	}
	if len(data) > maxLoginBytes {
		return nil, errors.New("too long for a login file")
	}
	return data, nil
}

// adminUID is the uid of the saved admin, or -1 if there is none.
func (s *system) adminUID() int {
	c, err := s.loadAdminConfig()
	if err != nil {
		return -1
	}
	a, err := s.lookupUser(c.Username)
	if err != nil || a == nil {
		return -1
	}
	return a.uid
}

func unwrapPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
