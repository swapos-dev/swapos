package firstboot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const usage = `usage: swapos init          first-boot wizard (data volume, admin, agent login, tailnet)
       swapos init apply    set up the saved admin on this boot (run by the image at boot)`

// Main runs "swapos init" and returns the exit status: 0 for success (also when
// steps were skipped), 1 for a failure, 2 for wrong usage.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return defaultSystem().main(os.Geteuid(), args, stdin, stdout, stderr)
}

func (s *system) main(euid int, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	applyOnly := len(args) == 1 && args[0] == "apply"
	if len(args) != 0 && !applyOnly {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if euid != 0 {
		fmt.Fprintln(stderr, "swapos init: must run as root (use: doas swapos init, or the console)")
		return 1
	}
	ctx := context.Background()
	if applyOnly {
		return s.bootApply(ctx, stdout)
	}
	w := &wizard{s: s, in: bufio.NewReader(stdin), out: stdout, echoOff: echoOffFor(stdin)}
	if err := w.run(ctx); err != nil {
		fmt.Fprintf(stderr, "swapos init: %v\n", err)
		return 1
	}
	return 0
}

// fingerprints are printed on the console, so that whoever reads it can tell
// which keys were just given root access.
func fingerprints(keys []PublicKey) string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Fingerprint()
	}
	return strings.Join(out, ",")
}

func restrictedNote(k PublicKey) string {
	return fmt.Sprintf("key %s is already in authorized_keys with options; no unrestricted copy was added, "+
		"so those options apply to it", k.Fingerprint())
}

// bootApply is "swapos init apply". Its lines go to the console.
func (s *system) bootApply(ctx context.Context, out io.Writer) int {
	rc := s.bootApplyAdmin(ctx, out)
	// The saved account policy is installed whatever happened to the admin, and
	// a failure here does not undo it.
	if s.bootApplyPolicy(ctx, out) != 0 {
		rc = 1
	}
	return rc
}

func (s *system) bootApplyPolicy(ctx context.Context, out io.Writer) int {
	res, n, err := s.installSavedPolicy(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(out, "swapos-admin: FAILED: %q\n", err.Error())
		return 1
	case res == policyInstalled:
		fmt.Fprintf(out, "swapos-admin: account policy installed from the data volume (accounts: %d)\n", n)
	case res == policyKept:
		fmt.Fprintf(out, "swapos-admin: the saved account policy was not installed: %s was provided at boot and is used\n", s.accountsFile)
	}
	return 0
}

func (s *system) bootApplyAdmin(ctx context.Context, out io.Writer) int {
	res, err := s.apply(ctx)
	switch {
	case errors.Is(err, errNoDataVolume):
		fmt.Fprintln(out, "swapos-admin: no data volume; nothing to apply")
	case errors.Is(err, errNotConfigured):
		fmt.Fprintln(out, "swapos-admin: no admin is configured (run: swapos init)")
	case err != nil:
		// %q: nothing from a file can put control characters on the console.
		fmt.Fprintf(out, "swapos-admin: FAILED: %q\n", err.Error())
		return 1
	default:
		for _, k := range res.restricted {
			fmt.Fprintf(out, "swapos-admin: warning: %s\n", restrictedNote(k))
		}
		fmt.Fprintf(out, "swapos-admin: ok user=%s keys=%s\n", res.name, fingerprints(res.keys))
	}
	return 0
}
