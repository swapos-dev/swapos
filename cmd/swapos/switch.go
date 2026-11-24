package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
)

// `swapos switch` is the manual trigger of ADR-0005.
func init() {
	register("switch", "move a job to another account: swapos switch <job-id> [account] [--strategy S]",
		func(args []string) int { return runSwitch(args, os.Stdout, os.Stderr) })
}

const switchUsage = `usage: swapos switch <job-id> [account] [--strategy S] [--socket PATH]

Asks that the job's next start or resume uses <account> (when it is eligible),
or, without an account, lets the policy choose with --strategy S (a comma
separated chain such as reset-soonest:weekly,best) instead of the configured one.
With neither, an earlier request is cleared.

A running process is not interrupted: the request applies when the job is next
started or resumed (after a usage limit, pause/resume, a restart or a handoff).
An account that is not eligible then is skipped by the policy.`

func runSwitch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("switch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	strategy := fs.String("strategy", "", "strategy chain for this one pick")
	socket := fs.String("socket", "", "daemon socket path")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintf(stderr, "swapos switch: a job id and at most one account are required\n\n%s\n", switchUsage)
		return 2
	}
	req := api.SwitchRequest{Strategy: *strategy}
	if len(pos) == 2 {
		req.Account = pos[1]
	}

	path := socketPath(*socket)
	c := api.NewClient(path)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := c.Switch(ctx, pos[0], req)
	if err != nil {
		fmt.Fprintf(stderr, "swapos switch: %v\n", describe(err, path))
		return 1
	}
	switch {
	case res.Account != "":
		fmt.Fprintf(stdout, "%s: next start uses account %s\n", res.Job.ID, res.Account)
	case res.Strategy != "":
		fmt.Fprintf(stdout, "%s: next start is picked with strategy %s\n", res.Job.ID, res.Strategy)
	default:
		fmt.Fprintf(stdout, "%s: manual request cleared\n", res.Job.ID)
	}
	if res.Account != "" || res.Strategy != "" {
		fmt.Fprintf(stdout, "applies %s\n", res.Applies)
	}
	return 0
}
