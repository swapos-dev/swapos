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
	"syscall"

	"github.com/swapos-dev/swapos/internal/account/creds"
)

// credentialsDirName is below the data volume: swaposd's default credentials_dir
// is /var/lib/swapos/accounts (docs/swaposd.md), so the daemon finds what the
// wizard stores without any setting.
const credentialsDirName = "accounts"

// maxLoginBytes is the size cap of .credentials.json in internal/account/creds.
const maxLoginBytes = 64 << 10

func (s *system) credentialsSource() *creds.FileSource {
	return &creds.FileSource{Dir: filepath.Join(s.dataDir, credentialsDirName)}
}

// withEchoOff runs fn with terminal echo off when the input is a terminal. If
// echo cannot be switched off on a terminal, nothing is read.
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
	var data []byte
	if answer == "-" {
		// A failed paste is fatal: its unread rest would be taken as answers.
		err = w.withEchoOff(func() (err error) { data, err = w.readJSONObject(); return })
		if err != nil {
			return fmt.Errorf("the pasted login was not read (%w); stopping, so that the rest of the paste is not taken as answers", err)
		}
		if data == nil {
			w.say("Skipped.")
			return nil
		}
	} else if data, err = readLoginFile(answer); err != nil {
		w.say("Not stored: %v", err)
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

// agentNotes says what the wizard did not do, and why.
func (w *wizard) agentNotes(name string) {
	w.say("The login is stored; swaposd does not use it yet. What is still to do by hand:\n"+
		"  1. List the account in /etc/swapos/accounts.yaml (docs/accounts.md):\n"+
		"       accounts:\n"+
		"         - name: %s\n"+
		"           kind: subscription\n"+
		"     swaposd runs the account pool only if that file exists, and then the static\n"+
		"     \"account:\" of swaposd.yaml must be empty. credentials_dir needs no setting.\n"+
		"  2. Restart swaposd (doas rc-service swaposd restart): it reads the file at start.\n"+
		"Not solved yet: /etc is rebuilt at every boot (ADR-0016), and the daemon reads\n"+
		"accounts.yaml only from /etc/swapos/ (the image starts it without options). Nothing on\n"+
		"the data volume replaces that file today, so after a reboot it must be written again\n"+
		"by whatever configures this VM at boot, before swaposd starts. The stored login itself\n"+
		"survives reboots.", name)
}

// readJSONObject reads lines until they form one JSON value, so that a pretty
// printed file works too, and never reads past it. nil data means an empty first
// line. Errors never contain the input.
func (w *wizard) readJSONObject() ([]byte, error) {
	var acc []byte
	for {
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
		t := bytes.TrimSpace(acc)
		switch {
		case len(t) == 0:
			return nil, nil
		case t[0] != '{':
			return nil, errors.New("not a JSON object")
		case json.Valid(t):
			return t, nil
		}
	}
}

// readLoginFile reads a login file: an absolute path, a regular file that is not
// a symlink, at most maxLoginBytes. Errors never contain the content.
func readLoginFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("the path must be absolute")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open the file: %w", unwrapPathErr(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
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

func unwrapPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
