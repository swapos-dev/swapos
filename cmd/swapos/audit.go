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

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/ctxguard"
)

// `swapos audit` shows the policy audit log (docs/policies.md, "Audit").
func init() {
	register("audit", "policy audit log: swapos audit [--session ID] [--decision D] [--since 1h] [--limit N] [--json]",
		func(args []string) int { return runAudit(args, os.Stdout, os.Stderr) })
}

const auditUsage = `usage: swapos audit [--session ID] [--decision allow|ask|deny|error] [--since 1h] [--limit 100] [--json]
                    [--socket PATH]

Asks the daemon; if it is not reachable, reads <state dir>/audit/ directly.`

const (
	auditDefaultLimit = 100
	auditSummaryWidth = 80
)

func runAudit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		session  = fs.String("session", "", "only this session id")
		decision = fs.String("decision", "", "only this decision (allow, ask, deny, error)")
		since    = fs.Duration("since", 0, "only records newer than this, e.g. 1h")
		limit    = fs.Int("limit", auditDefaultLimit, "show at most this many (the newest)")
		asJSON   = fs.Bool("json", false, "print JSON")
		socket   = fs.String("socket", "", "daemon socket path")
	)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch {
	case len(pos) > 0:
		fmt.Fprintf(stderr, "swapos audit: unexpected argument %s\n\n%s\n", pos[0], auditUsage)
		return 2
	case *decision != "" && !audit.ValidDecision(*decision):
		fmt.Fprintln(stderr, "swapos audit: --decision must be one of allow, ask, deny, error")
		return 2
	case *since < 0:
		fmt.Fprintln(stderr, "swapos audit: --since must be a positive duration, e.g. 30m")
		return 2
	case *limit < 1:
		fmt.Fprintln(stderr, "swapos audit: --limit must be at least 1")
		return 2
	}

	res, err := fetchAudit(api.AuditQuery{Session: *session, Decision: *decision, Since: *since, Limit: *limit},
		socketPath(*socket), stderr)
	if err != nil {
		fmt.Fprintf(stderr, "swapos audit: %v\n", err)
		return 1
	}
	if res.Skipped > 0 {
		fmt.Fprintf(stderr, "swapos audit: %d unreadable line(s) skipped\n", res.Skipped)
	}
	if *asJSON {
		if err := printJSON(stdout, res); err != nil {
			fmt.Fprintf(stderr, "swapos audit: %v\n", err)
			return 1
		}
		return 0
	}
	printAudit(stdout, res.Records)
	return 0
}

// fetchAudit asks the daemon and, when it cannot be reached (or has no audit log),
// reads the files itself and says so.
func fetchAudit(q api.AuditQuery, socket string, stderr io.Writer) (api.AuditResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := api.NewClient(socket)
	defer c.Close()
	res, err := c.AuditList(ctx, q)
	if err == nil {
		return res, nil
	}
	var se *api.StatusError
	if errors.As(err, &se) && se.Status != http.StatusNotImplemented {
		return res, err // the daemon answered and refused: that is the answer
	}
	dir, derr := ctxguard.StateDir()
	if derr != nil {
		return res, fmt.Errorf("%v; and no state dir to read: %v", err, derr)
	}
	dir = filepath.Join(dir, "audit")
	fmt.Fprintf(stderr, "swapos audit: daemon not reachable at %s; reading %s directly\n", socket, dir)
	f := audit.Filter{Session: q.Session, Decision: q.Decision, Limit: q.Limit}
	if q.Since > 0 {
		f.Since = time.Now().Add(-q.Since)
	}
	r, err := audit.Read(dir, f)
	return api.AuditResponse(r), err
}

func printAudit(w io.Writer, recs []audit.Record) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tDECISION\tTOOL\tRULES\tSUMMARY")
	for _, r := range recs {
		var ids []string
		for _, ru := range r.Rules {
			ids = append(ids, ru.ID)
		}
		summary := r.Summary
		if r.Decision == audit.Error && summary == "" {
			summary = r.Reason
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Time.Local().Format("2006-01-02 15:04:05"), r.Decision,
			dash(oneLine(r.Tool, 24)), dash(oneLine(strings.Join(ids, ","), 40)), oneLine(summary, auditSummaryWidth))
	}
	tw.Flush()
}

// oneLine flattens whitespace (control characters would break the table and can
// carry terminal escapes) and cuts to max runes with a trailing "…".
func oneLine(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
	if rs := []rune(s); len(rs) > max {
		return string(rs[:max-1]) + "…"
	}
	return s
}
