package firstboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	toolTailscale = "/usr/bin/tailscale"
	// secretDir holds the key file for the moment tailscale reads it: tmpfs, root.
	defaultSecretDir = "/run"
	// tailnetTimeout is passed to "tailscale up" so that it cannot wait forever
	// for a login that no key answers.
	tailnetTimeout = "45s"
	maxToolOutput  = 400
	keyFilePrefix  = ".swapos-authkey-"
)

// --- Step E -----------------------------------------------------------------

func (w *wizard) tailnetStep(ctx context.Context) error {
	answer, _, err := w.ask("Join a private network (Tailscale or headscale) now? [y/N]: ")
	if err != nil {
		return err
	}
	if answer != "y" && answer != "Y" {
		w.say("Skipped.")
		return nil
	}
	server, err := w.askLoginServer()
	if err != nil {
		return err
	}
	var key string
	err = w.withEchoOff(func() error {
		var ok bool
		var err error
		key, ok, err = w.ask("Pre-auth key (hidden on a terminal; empty to skip): ")
		if !ok {
			key = ""
		}
		return err
	})
	if err != nil {
		return err
	}
	if key == "" {
		w.say("Skipped.")
		return nil
	}
	if err := ValidateAuthKey(key); err != nil {
		w.say("Not used: %v.", err)
		return nil
	}
	if err := w.s.tailscaleUp(ctx, server, key); err != nil {
		w.say("Not joined: %v", err)
		return nil
	}
	w.say("Joined. The node state is kept on the data volume, so the node stays in the network after a reboot.")
	return nil
}

// askLoginServer returns "" for the default server of Tailscale.
func (w *wizard) askLoginServer() (string, error) {
	for range 3 {
		raw, ok, err := w.ask("Login server URL (https only; empty = Tailscale's own): ")
		if err != nil {
			return "", err
		}
		if !ok || raw == "" {
			return "", nil
		}
		u, err := ValidateLoginServer(raw)
		if err != nil {
			w.say("Not usable: %v", err)
			continue
		}
		return u, nil
	}
	return "", errors.New("no usable login server URL")
}

// tailscaleUp joins the network. The key goes through a file, never through the
// argument vector (which any local process can read) and never into a message.
func (s *system) tailscaleUp(ctx context.Context, server, key string) (err error) {
	dir := s.secretDir
	if dir == "" {
		dir = defaultSecretDir
	}
	d, err := s.openRootOnlyDir(dir)
	if err != nil {
		return fmt.Errorf("cannot use %s for the key file: %w", dir, err)
	}
	_ = d.Close()
	s.removeStaleKeyFiles(dir)
	// CreateTemp opens with O_EXCL and mode 0600.
	f, err := os.CreateTemp(dir, keyFilePrefix+"*")
	if err != nil {
		return errors.New("cannot create the key file")
	}
	path := f.Name()
	defer func() {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) && err == nil {
			err = errors.New("cannot remove the key file " + path)
		}
	}()
	if err := s.chown(f, s.ownerUID, s.ownerGID); err != nil {
		_ = f.Close()
		return errors.New("cannot protect the key file")
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return errors.New("cannot protect the key file")
	}
	if _, err := f.WriteString(key); err != nil {
		_ = f.Close()
		return errors.New("cannot write the key file")
	}
	if err := f.Close(); err != nil {
		return errors.New("cannot write the key file")
	}
	argv := []string{toolTailscale, "up", "--auth-key=file:" + path, "--timeout=" + tailnetTimeout}
	if server != "" {
		argv = append(argv, "--login-server="+server)
	}
	// An interrupt or a hangup stops tailscale and lets the deferred removal of
	// the key file run. Scoped to this command, so the prompts stay interruptible.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	out, exit, err := s.run(ctx, nil, argv...)
	switch {
	case err != nil:
		return errors.New(redact(err.Error(), key))
	case exit != 0:
		return fmt.Errorf("tailscale up exited with status %d: %q", exit, redact(string(out), key))
	}
	return nil
}

// redact removes the secret from text that is shown, and keeps it short.
func redact(text, secret string) string {
	text = strings.ReplaceAll(text, secret, "[removed]")
	text = strings.ToValidUTF8(text, "?")
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.TrimSpace(strings.ReplaceAll(text, secret, "[removed]"))
	if len(text) > maxToolOutput {
		cut := maxToolOutput
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "..."
	}
	return text
}

// removeStaleKeyFiles deletes key files that an earlier run left behind (it was
// killed before it could clean up). Only regular files owned by the owner of the
// wizard are removed; links are never followed.
func (s *system) removeStaleKeyFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), keyFilePrefix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if uid, ok := s.fileOwner(fi); !ok || uid != s.ownerUID {
			continue
		}
		_ = os.Remove(path)
	}
}
