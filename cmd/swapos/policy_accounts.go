package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/api"
)

// `swapos policy test [--project DIR] [--model M] [--long]` is the dry run of
// the account policy (ADR-0005). `swapos policy test --tool …` stays the
// dry run of the PreToolUse policy gate (policy.go); the two are told apart by
// the flags (policyTestKind).

// defaultAccountsFile is where the daemon reads accounts.yaml unless its config
// says otherwise; the offline dry run reads it from there (or --accounts).
const defaultAccountsFile = "/etc/swapos/accounts.yaml"

const accountPolicyUsage = `usage: swapos policy test [--project DIR] [--model M] [--long] [--json]
                          [--socket PATH] [--accounts FILE]

Shows which account the account policy would pick now for a new job, and why
every other account is not eligible. Asks the daemon; if it is not running,
evaluates accounts.yaml (--accounts, $SWAPOS_ACCOUNTS_FILE, else ` + defaultAccountsFile + `)
itself, where usage, running sessions and limits are unknown.
For the tool-call policy gate use: swapos policy test --tool NAME --input JSON`

// policyTestKind reports whether `policy test` args are for the tool-call gate
// (--tool, --input or --cwd given) or for the account policy.
func policyTestKind(args []string) (toolGate bool) {
	for _, a := range args {
		a = strings.TrimLeft(a, "-")
		if i := strings.IndexByte(a, '='); i >= 0 {
			a = a[:i]
		}
		switch a {
		case "tool", "input", "cwd":
			return true
		}
	}
	return false
}

func accountPolicyTest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("policy test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		project  = fs.String("project", "", "absolute project directory of the job (default: no project rules)")
		model    = fs.String("model", "", "model of the job, e.g. claude-opus-5-5")
		long     = fs.Bool("long", false, "a long task (matters near an account's expiry)")
		asJSON   = fs.Bool("json", false, "print JSON")
		socket   = fs.String("socket", "", "daemon socket path")
		accounts = fs.String("accounts", "", "accounts.yaml for the offline dry run")
	)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "swapos policy test: unexpected argument %s\n\n%s\n", pos[0], accountPolicyUsage)
		return 2
	}
	q := api.PolicyQuery{Model: *model, Long: *long}
	if *project != "" {
		abs, err := filepath.Abs(*project)
		if err != nil {
			fmt.Fprintf(stderr, "swapos policy test: --project: %v\n", err)
			return 2
		}
		q.Project = abs
	}

	res, err := fetchPolicyTest(q, socketPath(*socket), accountsFilePath(*accounts), stderr)
	if err != nil {
		fmt.Fprintf(stderr, "swapos policy test: %v\n", err)
		return 1
	}
	if *asJSON {
		if err := printJSON(stdout, res); err != nil {
			fmt.Fprintf(stderr, "swapos policy test: %v\n", err)
			return 1
		}
		return 0
	}
	printPolicyTest(stdout, res)
	return 0
}

func accountsFilePath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv("SWAPOS_ACCOUNTS_FILE"); v != "" {
		return v
	}
	return defaultAccountsFile
}

// fetchPolicyTest asks the daemon. When it cannot be reached it evaluates the
// accounts file itself and marks the result Offline. A daemon that answers with
// an error is the answer: static account mode has no policy to show.
func fetchPolicyTest(q api.PolicyQuery, socket, file string, stderr io.Writer) (api.PolicyTestResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := api.NewClient(socket)
	defer c.Close()
	res, err := c.PolicyTest(ctx, q)
	if err == nil {
		return res, nil
	}
	var se *api.StatusError
	if errors.As(err, &se) {
		if se.Status == http.StatusNotImplemented {
			return res, fmt.Errorf("%v (the daemon uses its static account: there is no account policy to test)", err)
		}
		return res, err
	}
	fmt.Fprintf(stderr, "swapos policy test: daemon not reachable at %s; evaluating %s offline (usage, running sessions and limits unknown)\n", socket, file)
	return offlinePolicyTest(q, file, time.Now())
}

// offlinePolicyTest evaluates accounts.yaml with an empty account table: no
// usage, nothing running, no limits.
func offlinePolicyTest(q api.PolicyQuery, file string, now time.Time) (api.PolicyTestResponse, error) {
	cfg, err := account.LoadConfig(file)
	if err != nil {
		return api.PolicyTestResponse{}, err
	}
	req := account.Request{Session: "dry-run", Project: q.Project, Model: q.Model, Long: q.Long}
	table := map[string]account.State{}
	res := api.NewPolicyTest(q, account.Pick(cfg, table, req, now), account.Explain(cfg, table, req, now))
	res.Offline = true
	return res, nil
}

func printPolicyTest(w io.Writer, r api.PolicyTestResponse) {
	if r.Offline {
		fmt.Fprintln(w, "offline: usage, running sessions and limits are unknown")
	}
	fmt.Fprintf(w, "request: project=%s model=%s long=%t\n", dash(r.Project), dash(r.Model), r.Long)
	switch {
	case r.Wait && !r.Until.IsZero():
		fmt.Fprintf(w, "result:  wait until %s: %s\n", r.Until.UTC().Format(time.RFC3339), r.Reason)
	case r.Wait:
		fmt.Fprintf(w, "result:  wait: %s\n", r.Reason)
	default:
		fmt.Fprintf(w, "result:  %s: %s\n", r.Picked, r.Reason)
	}
	if len(r.Chain) > 0 {
		fmt.Fprintf(w, "chain:   %s\n", strings.Join(r.Chain, " > "))
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ACCOUNT\tELIGIBLE\tPICKED\tDETAIL")
	for _, a := range r.Accounts {
		detail := strings.Join(a.Reasons, "; ")
		if a.Eligible {
			var sc []string
			for _, s := range a.Scores {
				if s.Known {
					sc = append(sc, fmt.Sprintf("%s=%g", s.Strategy, s.Value))
				} else {
					sc = append(sc, s.Strategy+"=?")
				}
			}
			detail = strings.Join(sc, " ")
		}
		if a.Trigger != "" && !a.Eligible {
			detail = joinNonEmpty("; ", detail, "trigger "+a.Trigger)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.Account, yesNo(a.Eligible), yesNo(a.Picked), dash(oneLine(detail, 100)))
	}
	tw.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
