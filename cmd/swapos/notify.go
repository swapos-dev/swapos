package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/ledger"
	"github.com/swapos-dev/swapos/internal/notify"
)

// `swapos notify ls` lists the notifications for the user (admin socket); the
// package also adds the notifier to `swapos hook` for running parent jobs.
func init() {
	notify.Register()
	register("notify", "notifications about your jobs: swapos notify ls [--since ID] [--follow]",
		func(args []string) int {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			return runNotify(ctx, args, os.Stdout, os.Stderr)
		})
}

const notifyUsage = `usage:
  swapos notify ls [--since ID] [--follow]

Without --since the newest 100 notifications are listed. --since ID lists all
after that id; --follow keeps printing new ones.

global flag: --socket PATH (default: $SWAPOS_SOCKET, else the daemon's default socket)`

// followEvery is how often --follow asks the daemon (shortened in tests).
var followEvery = 2 * time.Second

func runNotify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, notifyUsage)
		return 2
	}
	switch args[0] {
	case "ls", "list":
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, notifyUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "swapos notify: unknown subcommand %q\n\n%s\n", args[0], notifyUsage)
		return 2
	}
	fs := flag.NewFlagSet("notify ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", "", "daemon socket path")
	since := fs.Int64("since", -1, "only notifications after this id")
	follow := fs.Bool("follow", false, "keep printing new notifications")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	sinceSet := false
	fs.Visit(func(f *flag.Flag) { sinceSet = sinceSet || f.Name == "since" })
	if fs.NArg() > 0 || (sinceSet && *since < 0) {
		fmt.Fprintln(stderr, notifyUsage)
		return 2
	}
	path := socketPath(*socket)
	c := api.NewClient(path)
	defer c.Close()
	if err := listNotifications(ctx, c, *since, *follow, stdout); err != nil {
		if ctx.Err() != nil {
			return 0 // interrupted
		}
		fmt.Fprintf(stderr, "swapos notify ls: %v\n", describe(err, path))
		return 1
	}
	return 0
}

// listNotifications prints the notifications after since (negative: the newest
// page), reading page by page, and with follow polls until ctx is done.
func listNotifications(ctx context.Context, c *api.Client, since int64, follow bool, w io.Writer) error {
	for {
		newest := since < 0
		limit := 0 // the server default
		if !newest {
			limit = api.MaxNotifications
		}
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		evs, err := c.Notifications(rctx, since, limit)
		cancel()
		if err != nil {
			return err
		}
		for _, e := range evs {
			// The detail may hold text a job wrote: no control characters reach the
			// terminal.
			if _, err := fmt.Fprintf(w, "%d  %s  %s  %s  %s\n", e.ID, stamp(e.At), e.JobID, e.Kind,
				ledger.Clean(e.Detail, notify.MaxDetailBytes)); err != nil {
				return err
			}
			since = e.ID
		}
		since = max(since, 0)
		if !newest && len(evs) == api.MaxNotifications {
			continue // there may be more
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(followEvery):
		}
	}
}
