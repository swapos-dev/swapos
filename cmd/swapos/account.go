package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
)

// `swapos account …` shows and changes the account pool of swaposd
// (docs/accounts.md, docs/api.md).
func init() {
	register("account", "account pool: swapos account <ls|drain|undrain|unlimit|relogin-done|set>",
		func(args []string) int { return runAccount(args, os.Stdout, os.Stderr) })
}

const accountUsage = `usage:
  swapos account ls [--json] [--refresh]
  swapos account drain <name>
  swapos account undrain <name>
  swapos account unlimit <name>
  swapos account relogin-done <name>
  swapos account set <name> --expires YYYY-MM-DD|RFC3339|none

  ls         the account table: usage windows, running sessions and whether the
             policy would give an account new work now (and why not)
  --refresh  poll every account's usage first; the poller keeps its spacing and
             its blocks, so some accounts may keep their old reading
  drain      stop an account from taking new work (running sessions finish)
  unlimit    drop the limit swaposd holds an account under (a limit event it
             recorded from a job's transcript) when you know it is not real
  refresh    at most 4 per account and hour; asking more is answered 429
  relogin-done  clear the "relogin required" mark of an account after you signed
             in again (it also clears by itself once the stored login changes)
  set        override expires_at of an account (none = use accounts.yaml again)

global flag: --socket PATH (default: $SWAPOS_SOCKET, else the daemon's default socket)
Changes are stored by swaposd next to its state; accounts.yaml is never rewritten.`

// accountTimeout bounds one invocation (a --refresh polls every account).
const accountTimeout = 60 * time.Second

func runAccount(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, accountUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, accountUsage)
		return 0
	case "ls", "list", "drain", "undrain", "unlimit", "relogin-done", "set":
	default:
		fmt.Fprintf(stderr, "swapos account: unknown subcommand %q\n\n%s\n", verb, accountUsage)
		return 2
	}
	fs := flag.NewFlagSet("account "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", "", "daemon socket path")
	var (
		asJSON  = new(bool)
		refresh = new(bool)
		expires = new(string)
	)
	switch verb {
	case "ls", "list":
		fs.BoolVar(asJSON, "json", false, "print JSON")
		fs.BoolVar(refresh, "refresh", false, "poll every account's usage first")
	case "set":
		fs.StringVar(expires, "expires", "", "new expires_at: YYYY-MM-DD, RFC 3339 or none")
	}
	pos, err := parseInterspersed(fs, rest)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "swapos account %s: %s\n", verb, fmt.Sprintf(format, a...))
		return 2
	}
	switch verb {
	case "ls", "list":
		if len(pos) > 0 {
			return fail("unexpected argument %s", pos[0])
		}
	case "drain", "undrain", "unlimit", "relogin-done":
		if len(pos) != 1 {
			return fail("exactly one account name is required")
		}
	case "set":
		set := false
		fs.Visit(func(f *flag.Flag) { set = set || f.Name == "expires" })
		switch {
		case len(pos) != 1:
			return fail("exactly one account name is required")
		case !set:
			return fail("nothing to set: give --expires")
		}
	}

	path := socketPath(*socket)
	c := api.NewClient(path)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), accountTimeout)
	defer cancel()

	var runErr error
	switch verb {
	case "ls", "list":
		runErr = accountLs(ctx, c, stdout, stderr, *asJSON, *refresh, time.Now())
	case "drain":
		var v api.AccountView
		if v, runErr = c.Drain(ctx, pos[0]); runErr == nil {
			fmt.Fprintf(stdout, "%s: drained (takes no new work; %d running)\n", v.Name, v.Running)
		}
	case "undrain":
		var v api.AccountView
		if v, runErr = c.Undrain(ctx, pos[0]); runErr == nil {
			fmt.Fprintf(stdout, "%s: undrained (%s)\n", v.Name, accountState(v, time.Now()))
		}
	case "unlimit":
		var v api.AccountView
		if v, runErr = c.Unlimit(ctx, pos[0]); runErr == nil {
			fmt.Fprintf(stdout, "%s: limit hold dropped (%s)\n", v.Name, accountState(v, time.Now()))
		}
	case "relogin-done":
		var v api.AccountView
		if v, runErr = c.ReloginDone(ctx, pos[0]); runErr == nil {
			fmt.Fprintf(stdout, "%s: relogin mark cleared (%s)\n", v.Name, accountState(v, time.Now()))
		}
	case "set":
		var v api.AccountView
		if v, runErr = c.SetExpires(ctx, pos[0], *expires); runErr == nil {
			fmt.Fprintf(stdout, "%s: expires %s\n", v.Name, expiresText(v.ExpiresAt))
		}
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "swapos account %s: %v\n", verb, describe(runErr, path))
		return 1
	}
	return 0
}

func accountLs(ctx context.Context, c *api.Client, stdout, stderr io.Writer, asJSON, refresh bool, now time.Time) error {
	rows, err := c.Accounts(ctx)
	if err != nil {
		return err
	}
	if refresh {
		for _, r := range rows {
			_, err := c.RefreshAccount(ctx, r.Name)
			var se *api.StatusError
			switch {
			case err == nil:
			case errors.As(err, &se) && se.Status == 429:
				fmt.Fprintf(stderr, "swapos account ls: %s: %s (try again in %s)\n", r.Name, se.Message, se.RetryAfter.Round(time.Second))
			case errors.As(err, &se) && se.Status == 501:
				return err // no usage source at all: no point asking the others
			default:
				fmt.Fprintf(stderr, "swapos account ls: refresh %s: %v\n", r.Name, err)
			}
		}
		if rows, err = c.Accounts(ctx); err != nil {
			return err
		}
	}
	if asJSON {
		if rows == nil {
			rows = []api.AccountView{}
		}
		return printJSON(stdout, rows)
	}
	printAccounts(stdout, rows, now)
	return nil
}

// printAccounts writes the account table. now is passed in so the relative
// times are testable.
func printAccounts(w io.Writer, rows []api.AccountView, now time.Time) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\t5H\tWEEKLY\tMODEL-WEEKLY\tRESETS\tEXPIRES\tRUN\tTOKEN\tSTATE\tREASON")
	for _, r := range rows {
		reason := r.Reason
		if len(r.Usage) == 0 && r.Poll.LastError != "" {
			reason = joinNonEmpty("; ", reason, "usage unknown ("+r.Poll.LastError+")")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", r.Name, r.Kind,
			pct(r.Usage, "5h"), pct(r.Usage, "weekly"), modelWeekly(r.Usage), resets(r.Usage, now),
			expiresShort(r.ExpiresAt), r.Running, tokenState(r, now), accountState(r, now), dash(oneLine(reason, 70)))
	}
	tw.Flush()
}

func pct(u map[string]api.WindowView, w string) string {
	v, ok := u[w]
	if !ok {
		return "?"
	}
	return fmt.Sprintf("%.0f%%", v.UsedPct)
}

// modelWeekly lists the per-model weekly windows ("opus 31%,sonnet 4%").
func modelWeekly(u map[string]api.WindowView) string {
	var parts []string
	for w, v := range u {
		if fam, ok := strings.CutPrefix(w, "weekly:"); ok {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", fam, v.UsedPct))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// resets shows the time left of the 5h and weekly windows ("5h 1h58m wk 3d4h").
func resets(u map[string]api.WindowView, now time.Time) string {
	var parts []string
	for _, w := range []struct{ name, label string }{{"5h", "5h"}, {"weekly", "wk"}} {
		if v, ok := u[w.name]; ok && v.ResetsAt.After(now) {
			parts = append(parts, w.label+" "+shortDur(v.ResetsAt.Sub(now)))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// shortDur is a duration with two units at most: 1h58m, 3d4h, 45m.
func shortDur(d time.Duration) string {
	d = d.Round(time.Minute)
	days, h, m := int(d/(24*time.Hour)), int(d/time.Hour)%24, int(d/time.Minute)%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, h)
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

func expiresShort(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02")
}

func expiresText(t time.Time) string {
	if t.IsZero() {
		return "not set (accounts.yaml applies)"
	}
	return t.UTC().Format(time.RFC3339)
}

// tokenState is the TOKEN column (ADR-0013): ok, expires in N min, relogin
// required, refresh off. A running account shows ok: its job refreshes the
// login itself, and the stored expiry may lag behind until the job ends.
func tokenState(v api.AccountView, now time.Time) string {
	switch {
	case v.Relogin:
		return "relogin required"
	case v.Kind == "api_key":
		return "-"
	case !v.RefreshEnabled:
		return "refresh off"
	case v.Refreshing:
		return "refreshing"
	case v.Running > 0:
		return "ok"
	case v.TokenExpiresAt.IsZero():
		return "-"
	case !v.TokenExpiresAt.After(now):
		return "expired"
	case v.TokenExpiresAt.Sub(now) > 15*time.Minute:
		return "ok"
	}
	return fmt.Sprintf("expires in %d min", int(v.TokenExpiresAt.Sub(now).Round(time.Minute)/time.Minute))
}

// accountState is one word for the STATE column.
func accountState(v api.AccountView, now time.Time) string {
	switch {
	case v.Eligible:
		return "ok"
	case v.Drained:
		return "drained"
	case v.LimitedUntil.After(now):
		return "limited"
	case v.Unavailable:
		return "no-creds"
	case !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt):
		return "expired"
	}
	return "wait"
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
