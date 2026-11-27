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

// readLine returns the next line without surrounding white space. ok is false at
// the end of the input.
func (w *wizard) readLine() (line string, ok bool, err error) {
	var b []byte
	long := false
	for {
		chunk, err := w.in.ReadSlice('\n')
		if len(b)+len(chunk) > maxKeyLine+2 {
			long = true
		} else {
			b = append(b, chunk...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return "", false, nil
		case err != nil:
			return "", false, err
		case long:
			return "", true, errLineTooLong
		}
		return strings.TrimSpace(string(b)), true, nil
	}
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
		out, exit, err := w.s.run(ctx, nil, toolBlkid, "-p", "-c", "/dev/null", "-s", "LABEL", "-o", "value", m.source)
		if err != nil || exit != 0 || strings.TrimSpace(string(out)) != dataLabel {
			w.say("WARNING: its label is not %q, so the image will not mount it at the next boot.", dataLabel)
		}
		return nil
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
	for _, d := range disks {
		if d.reason != "" {
			w.say("  not offered: %s (%s)", d.path, d.reason)
			continue
		}
		offered = append(offered, d.path)
		w.say("  blank disk:  %s, %s", d.path, gib(d.size))
	}
	if len(offered) == 0 {
		w.say("No completely blank disk of 1 GiB or more. Attach an empty disk and run swapos init again.")
		return nil
	}
	w.say("The data volume is made on one blank disk. Check that it is the right one.")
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
	w.say("Formatting %s ...", answer)
	if err := w.s.formatDisk(ctx, answer); err != nil {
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
		if errors.Is(err, ErrPrivateKey) {
			w.say("REFUSED: %v", err)
			w.discardPrivateKey()
			return nil, errors.New("a private key was pasted; nothing was saved")
		}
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

// discardPrivateKey reads the rest of a pasted private key, so that it does not
// end up at the shell prompt (and in its history) when the wizard exits.
func (w *wizard) discardPrivateKey() {
	w.say("Discarding the rest of it (press Ctrl-D if nothing more follows) ...")
	for {
		line, ok, err := w.readLine()
		if errors.Is(err, errLineTooLong) {
			continue
		}
		if err != nil || !ok || strings.HasPrefix(line, "-----END") ||
			strings.HasPrefix(line, "---- END") || strings.HasPrefix(line, "Private-MAC:") {
			return
		}
	}
}

// --- Step C -----------------------------------------------------------------

func (w *wizard) applyStep(ctx context.Context) error {
	name, err := w.s.apply(ctx)
	if errors.Is(err, errNotConfigured) {
		w.say("No admin is configured: nothing to apply.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot set up the admin: %w", err)
	}
	w.say("The admin %q is set up: log in with one of the keys; doas gives root without a password.\n"+
		"The same happens at every boot.", name)
	return nil
}
