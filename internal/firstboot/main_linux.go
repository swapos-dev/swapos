package firstboot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

const usage = `usage: swapos init          first-boot wizard (data volume, admin user and SSH keys)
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
	w := &wizard{s: s, in: bufio.NewReader(stdin), out: stdout}
	if err := w.run(ctx); err != nil {
		fmt.Fprintf(stderr, "swapos init: %v\n", err)
		return 1
	}
	return 0
}

// bootApply is "swapos init apply". Its lines go to the console.
func (s *system) bootApply(ctx context.Context, out io.Writer) int {
	name, err := s.apply(ctx)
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
		fmt.Fprintf(out, "swapos-admin: ok user=%s\n", name)
	}
	return 0
}
