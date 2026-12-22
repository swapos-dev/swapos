package firstboot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// wizard asks plain line based questions, so that it works on a serial console
// and with the answers piped to it. Every answer is one line ending in a newline;
// input that ends before the newline is no answer.
type wizard struct {
	s *system
	// in is the only reader of the input: a second buffered reader would lose
	// piped lines.
	in  *bufio.Reader
	out io.Writer
	// formatted: this run made the data volume.
	formatted bool
	// echoOff switches terminal echo off for secrets; nil if the input is no file.
	echoOff echoOffFunc
}

// errStop ends the wizard without failing: later steps cannot run.
var errStop = errors.New("stop")

type step struct {
	title string
	run   func(ctx context.Context) error
}

// steps are run in order. Each one reports what is already configured and can be
// skipped. Later parts of the wizard are added here.
func (w *wizard) steps() []step {
	return []step{
		{"Data volume", w.dataVolumeStep},
		{"Admin user and SSH keys", w.adminStep},
		{"Apply to this boot", w.applyStep},
		{"Agent account login (optional)", w.agentStep},
		{"Private network (optional)", w.tailnetStep},
	}
}

func (w *wizard) run(ctx context.Context) error {
	steps := w.steps()
	for i, st := range steps {
		w.say("\n[%d/%d] %s", i+1, len(steps), st.title)
		if err := st.run(ctx); errors.Is(err, errStop) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if w.formatted {
		w.say("\nReboot now (doas reboot) so that all services start on the new data volume.\n" +
			"The SSH host key of this machine changes once with that reboot.")
	}
	return nil
}

func (w *wizard) say(format string, args ...any) {
	fmt.Fprintf(w.out, format+"\n", args...)
}

var errLineTooLong = errors.New("the line is too long")

var errPrivateKeyPasted = errors.New("a private key was pasted; the wizard stops here")

// keyMarks says what a line, however long, shows of a private key.
type keyMarks struct {
	private bool // it looks like part of one
	end     bool // it holds the last line of one
}

// readRaw returns the next line without surrounding white space. ok is false at
// the end of the input.
func (w *wizard) readRaw() (line string, marks keyMarks, ok bool, err error) {
	var b []byte
	long := false
	for first := true; ; first = false {
		chunk, err := w.in.ReadSlice('\n')
		text := strings.TrimSpace(string(chunk))
		if (first && looksPrivate(text)) || strings.Contains(text, "PRIVATE KEY") {
			marks.private = true
		}
		if (first && endsPrivateKey(text)) || strings.Contains(text, "-----END") {
			marks.end = true
		}
		if len(b)+len(chunk) > maxKeyLine+2 {
			long = true
		} else {
			b = append(b, chunk...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return "", marks, false, nil
		case err != nil:
			return "", marks, false, err
		case long:
			return "", marks, true, errLineTooLong
		}
		return strings.TrimSpace(string(b)), marks, true, nil
	}
}

// readLine is the only way an answer is read, at every prompt. A private key is
// refused wherever it is pasted, never repeated, and the rest of the paste is
// read away.
func (w *wizard) readLine() (line string, ok bool, err error) {
	line, marks, ok, err := w.readRaw()
	if marks.private {
		w.say("REFUSED: %v", ErrPrivateKey)
		if !marks.end {
			w.discardPrivateKey()
		}
		return "", false, errPrivateKeyPasted
	}
	return line, ok, err
}

func (w *wizard) ask(prompt string) (string, bool, error) {
	fmt.Fprint(w.out, prompt)
	return w.readLine()
}

// --- Step A -----------------------------------------------------------------

func (w *wizard) dataVolumeStep(ctx context.Context) error {
	m, mounted, err := w.s.dataVolume()
	if err != nil {
		return err
	}
	if mounted {
		w.say("Already mounted: %s at %s.", m.source, w.s.dataDir)
		// The same checks as at every boot: settings are saved only where apply
		// accepts them.
		if err := w.s.checkDataDevice(ctx, m); err != nil {
			return err
		}
		root, err := w.s.openRootOnlyDir(w.s.dataDir)
		if err != nil {
			return fmt.Errorf("the data volume cannot be used: %w; check what is on it, "+
				"then make its top directory belong to root and not writable by group or others", err)
		}
		return root.Close()
	}
	if err := w.makeDataVolume(ctx); err != nil {
		return err
	}
	if !w.formatted {
		w.say("The remaining steps need the data volume: settings saved anywhere else would be lost.")
		return errStop
	}
	return nil
}

// makeDataVolume offers the blank disks. It returns nil when nothing was done.
func (w *wizard) makeDataVolume(ctx context.Context) error {
	labelled, err := w.s.labelledDevices(ctx)
	if err != nil {
		return fmt.Errorf("cannot search for the label %s: %w", dataLabel, err)
	}
	if len(labelled) > 0 {
		w.say("%s already carries the label %s but is not mounted at %s.\n"+
			"Nothing will be formatted. Check that file system (fsck.ext4) and reboot.",
			strings.Join(labelled, ", "), dataLabel, w.s.dataDir)
		return nil
	}
	disks, err := w.s.disks(ctx)
	if err != nil {
		return fmt.Errorf("cannot list the disks: %w", err)
	}
	var offered []string
	listed := map[string]diskInfo{}
	for _, d := range disks {
		if d.reason != "" {
			w.say("  not offered: %s (%s)", d.path, d.reason)
			continue
		}
		offered = append(offered, d.path)
		listed[d.path] = d
		w.say("  blank disk:  %s, %s", d.path, d.id.describe())
	}
	if len(offered) == 0 {
		w.say("No completely blank disk of 1 GiB or more. Attach an empty disk and run swapos init again.")
		return nil
	}
	w.say("The data volume is made on one blank disk. Check that it is the right one.\n" +
		"So far only the start and the end of each disk were checked. The chosen disk is read\n" +
		"completely and verified to be blank before it is formatted; on large disks this takes long.")
	answer, ok, err := w.ask("Type the full path of the disk to format (empty to skip): ")
	if err != nil {
		return err
	}
	if !ok || answer == "" {
		w.say("Skipped: nothing was formatted.")
		return nil
	}
	if !slices.Contains(offered, answer) {
		return errors.New("that is not one of the offered disks; nothing was formatted")
	}
	if err := w.s.formatDisk(ctx, listed[answer], w.out); err != nil {
		return err
	}
	w.formatted = true
	w.say("%s is formatted (ext4, label %s) and mounted at %s.", answer, dataLabel, w.s.dataDir)
	return nil
}

// --- Step B -----------------------------------------------------------------

func (w *wizard) adminStep(ctx context.Context) error {
	old, err := w.s.loadAdminConfig()
	switch {
	case err == nil:
		keys, err := old.keys()
		if err != nil {
			return err
		}
		w.say("Configured: admin %q with %d key(s):", old.Username, len(keys))
		w.showKeys(keys)
	case errors.Is(err, errNotConfigured):
	default:
		w.say("The saved admin configuration cannot be used: %v", err)
	}
	if !errors.Is(err, errNotConfigured) {
		answer, _, err := w.ask("Replace it? [y/N]: ")
		if err != nil {
			return err
		}
		if answer != "y" && answer != "Y" {
			w.say("Kept.")
			return nil
		}
	}

	name, err := w.askUsername()
	if err != nil || name == "" {
		return err
	}
	keys, err := w.askKeys()
	if err != nil || len(keys) == 0 {
		return err
	}
	c := adminConfig{Version: configVersion, Username: name}
	for _, k := range keys {
		c.SSHKeys = append(c.SSHKeys, k.Line())
	}
	if err := w.s.saveAdminConfig(c); err != nil {
		return fmt.Errorf("cannot save the admin: %w", err)
	}
	w.say("Saved admin %q with %d key(s):", name, len(keys))
	w.showKeys(keys)
	if old.Username != "" {
		w.say("An earlier admin account and removed keys stay on this boot's system until the next reboot.")
	}
	return nil
}

func (w *wizard) showKeys(keys []PublicKey) {
	for _, k := range keys {
		w.say("  %s %s %s", k.Type, k.Fingerprint(), k.Comment)
	}
}

// askUsername returns "" if the step is skipped.
func (w *wizard) askUsername() (string, error) {
	for range 3 {
		name, ok, err := w.ask("Admin user name (empty to skip): ")
		if err != nil {
			return "", err
		}
		if !ok || name == "" {
			w.say("Skipped.")
			return "", nil
		}
		if _, err := w.s.checkAdminAccount(name); err != nil {
			w.say("Not usable: %v", err)
			continue
		}
		return name, nil
	}
	return "", errors.New("no usable user name")
}

// askKeys reads public keys, one per line, up to an empty line. It returns none
// if the step is skipped. Nothing is saved from input that stops early.
func (w *wizard) askKeys() ([]PublicKey, error) {
	w.say("Paste one or more SSH public keys, one per line. End with an empty line.")
	var keys []PublicKey
	seen := map[string]bool{}
	rejected := 0
	for {
		line, ok, err := w.readLine()
		if errors.Is(err, errLineTooLong) {
			rejected++
			w.say("Rejected a line: %v", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("the input ended before the empty line; nothing was saved")
		}
		if line == "" {
			break
		}
		k, err := ParsePublicKey(line)
		if err != nil {
			rejected++
			w.say("Rejected a line: %v", err)
			continue
		}
		if id := k.Type + " " + k.Blob; !seen[id] {
			if len(keys) == maxKeys {
				return nil, fmt.Errorf("more than %d keys; nothing was saved", maxKeys)
			}
			seen[id] = true
			keys = append(keys, k)
		}
	}
	switch {
	case len(keys) == 0 && rejected > 0:
		return nil, errors.New("no valid key; nothing was saved")
	case len(keys) == 0:
		w.say("Skipped.")
	case rejected > 0:
		w.say("%d line(s) were rejected and are not saved.", rejected)
	}
	return keys, nil
}

// endsPrivateKey recognises the last line of the usual private key formats.
func endsPrivateKey(line string) bool {
	return strings.HasPrefix(line, "-----END") || strings.HasPrefix(line, "---- END") ||
		strings.HasPrefix(line, "Private-MAC:")
}

// discardPrivateKey reads the rest of a pasted private key, so that it does not
// end up at the shell prompt (and in its history) when the wizard exits.
func (w *wizard) discardPrivateKey() {
	w.say("Discarding the rest of it (press Ctrl-D if nothing more follows) ...")
	for {
		_, marks, ok, err := w.readRaw()
		if (err != nil && !errors.Is(err, errLineTooLong)) || !ok || marks.end {
			return
		}
	}
}

// --- Step C -----------------------------------------------------------------

func (w *wizard) applyStep(ctx context.Context) error {
	res, err := w.s.apply(ctx)
	if errors.Is(err, errNotConfigured) {
		w.say("No admin is configured: nothing to apply.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot set up the admin (the doas rule of swapos init is not in place): %w", err)
	}
	for _, k := range res.restricted {
		w.say("Note: %s.", restrictedNote(k))
	}
	w.say("The admin %q is set up: log in with one of the keys; doas gives root without a password.\n"+
		"The same happens at every boot.", res.name)
	return nil
}
