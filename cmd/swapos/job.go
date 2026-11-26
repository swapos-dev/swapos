package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

// `swapos job …` drives the daemon's job API (docs/api.md).
func init() {
	register("job", "supervised jobs: swapos job <submit|ls|show|logs|tree|pause|resume|kill|retry>",
		func(args []string) int { return runJob(args, os.Stdout, os.Stderr) })
}

const jobUsage = `usage:
  swapos job submit --dir D (--prompt P | --prompt-file F) [--id ID] [--model M] [--parent ID]
                    [--project NAME] [--expected 30m] [--max-runtime 4h] [--allowed-tools a,b]
  swapos job ls [--state S]... [--json]
  swapos job show ID [--json]
  swapos job logs ID [-n 200]
  swapos job tree ID
  swapos job pause|resume|kill|retry ID [--reason R]

global flag: --socket PATH (default: $SWAPOS_SOCKET, else the daemon's default socket)`

func runJob(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, jobUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	fs := flag.NewFlagSet("job "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	socket := fs.String("socket", "", "daemon socket path")
	jc := &jobCmd{out: stdout, err: stderr}

	var run func(ctx context.Context, c *api.Client, pos []string) error
	switch verb {
	case "submit":
		fs.StringVar(&jc.dir, "dir", "", "working directory of the job (default: current directory)")
		fs.StringVar(&jc.prompt, "prompt", "", "first prompt")
		fs.StringVar(&jc.promptFile, "prompt-file", "", "read the first prompt from a file (- = stdin)")
		fs.StringVar(&jc.id, "id", "", "job id (generated if empty)")
		fs.StringVar(&jc.model, "model", "", "model")
		fs.StringVar(&jc.parent, "parent", "", "parent job id")
		fs.StringVar(&jc.project, "project", "", "project name")
		fs.StringVar(&jc.expected, "expected", "", "expected duration, e.g. 30m")
		fs.StringVar(&jc.maxRuntime, "max-runtime", "", "runtime limit, e.g. 4h")
		fs.StringVar(&jc.tools, "allowed-tools", "", "comma-separated allowed tools")
		run = jc.submit
	case "ls", "list":
		fs.Var(&jc.states, "state", "only jobs in this state (repeatable)")
		fs.BoolVar(&jc.json, "json", false, "print JSON")
		run = jc.ls
	case "show":
		fs.BoolVar(&jc.json, "json", false, "print JSON")
		run = jc.show
	case "logs":
		fs.IntVar(&jc.lines, "n", 200, "number of lines")
		run = jc.logs
	case "tree":
		run = jc.tree
	case "pause", "resume", "kill", "retry":
		fs.StringVar(&jc.reason, "reason", "", "reason")
		run = func(ctx context.Context, c *api.Client, pos []string) error { return jc.action(ctx, c, verb, pos) }
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, jobUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "swapos job: unknown subcommand %q\n\n%s\n", verb, jobUsage)
		return 2
	}

	pos, err := parseInterspersed(fs, rest)
	if err != nil {
		return 2
	}
	path := socketPath(*socket)
	c := api.NewClient(path)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := run(ctx, c, pos); err != nil {
		if _, ok := err.(usageError); ok {
			fmt.Fprintf(stderr, "swapos job %s: %v\n", verb, err)
			return 2
		}
		fmt.Fprintf(stderr, "swapos job %s: %v\n", verb, describe(err, path))
		return 1
	}
	return 0
}

// socketPath is --socket, else $SWAPOS_SOCKET, else the daemon's default.
func socketPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv("SWAPOS_SOCKET"); v != "" {
		return v
	}
	return api.DefaultSocket()
}

// describe adds a hint when the daemon is simply not reachable.
func describe(err error, socket string) error {
	if _, ok := err.(*api.StatusError); ok {
		return err
	}
	if strings.Contains(err.Error(), "connect") {
		return fmt.Errorf("cannot reach the daemon at %s (is swaposd running?): %w", socket, err)
	}
	return err
}

type usageError string

func (u usageError) Error() string { return string(u) }

// parseInterspersed parses flags that may appear before or after positional
// arguments (`swapos job show ID --json`).
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type jobCmd struct {
	out, err io.Writer

	dir, prompt, promptFile, id, model, parent, project string
	expected, maxRuntime, tools                         string
	states                                              multiFlag
	json                                                bool
	lines                                               int
	reason                                              string
}

func oneID(pos []string) (string, error) {
	if len(pos) != 1 {
		return "", usageError("exactly one job id is required")
	}
	return pos[0], nil
}

func (j *jobCmd) submit(ctx context.Context, c *api.Client, pos []string) error {
	if len(pos) > 0 {
		return usageError("unexpected argument " + pos[0])
	}
	prompt := j.prompt
	switch {
	case prompt != "" && j.promptFile != "":
		return usageError("use either --prompt or --prompt-file, not both")
	case j.promptFile == "-":
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		prompt = string(b)
	case j.promptFile != "":
		b, err := os.ReadFile(j.promptFile)
		if err != nil {
			return err
		}
		prompt = string(b)
	}
	if strings.TrimSpace(prompt) == "" {
		return usageError("--prompt or --prompt-file is required")
	}
	dir := j.dir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	var tools []string
	for _, t := range strings.Split(j.tools, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tools = append(tools, t)
		}
	}
	v, err := c.Submit(ctx, api.SubmitRequest{
		ID: j.id, ParentID: j.parent, Project: j.project,
		ExpectedDuration: j.expected, MaxRuntime: j.maxRuntime,
		Spec: job.RunSpec{Dir: dir, Prompt: prompt, Model: j.model, AllowedTools: tools},
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(j.out, v.ID)
	return nil
}

func (j *jobCmd) ls(ctx context.Context, c *api.Client, pos []string) error {
	if len(pos) > 0 {
		return usageError("unexpected argument " + pos[0])
	}
	jobs, err := c.List(ctx, j.states...)
	if err != nil {
		return err
	}
	if j.json {
		return printJSON(j.out, jobs)
	}
	tw := tabwriter.NewWriter(j.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tPROJECT\tPARENT\tCREATED\tREASON")
	for _, v := range jobs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.ID, v.State, dash(v.Project), dash(v.ParentID),
			v.CreatedAt.Local().Format("2006-01-02 15:04"), v.Reason)
	}
	return tw.Flush()
}

func (j *jobCmd) show(ctx context.Context, c *api.Client, pos []string) error {
	id, err := oneID(pos)
	if err != nil {
		return err
	}
	v, err := c.Get(ctx, id)
	if err != nil {
		return err
	}
	evs, err := c.Events(ctx, id)
	if err != nil {
		return err
	}
	if len(evs) > 20 {
		evs = evs[len(evs)-20:]
	}
	if j.json {
		return printJSON(j.out, struct {
			Job    api.JobView     `json:"job"`
			Events []api.EventView `json:"events"`
		}{v, evs})
	}
	tw := tabwriter.NewWriter(j.out, 0, 4, 2, ' ', 0)
	row := func(k, val string) { fmt.Fprintf(tw, "%s:\t%s\n", k, val) }
	row("id", v.ID)
	row("state", v.State)
	row("reason", dash(v.Reason))
	row("project", dash(v.Project))
	row("parent", dash(v.ParentID))
	row("session", dash(v.Session))
	row("account", dash(v.Account))
	row("created", stamp(v.CreatedAt))
	row("started", stamp(v.StartedAt))
	row("finished", stamp(v.FinishedAt))
	row("progress", stamp(v.LastProgress))
	row("restarts", fmt.Sprint(v.Restarts))
	row("nudges", fmt.Sprint(v.Nudges))
	if err := tw.Flush(); err != nil {
		return err
	}
	if l := v.Ledger; l != nil {
		// The text is the job's own (stripped of control characters by the daemon).
		fmt.Fprintf(j.out, "\nledger: %d steps, %d files changed, %d commits\n", l.Steps, l.FilesChanged, len(l.Commits))
		for _, s := range l.RecentSteps {
			fmt.Fprintf(j.out, "  step    %s\n", s)
		}
		for _, f := range l.RecentFiles {
			fmt.Fprintf(j.out, "  file    %s\n", f)
		}
		for _, c := range l.Commits {
			fmt.Fprintf(j.out, "  commit  %s\n", c)
		}
		if l.NextStep != "" {
			fmt.Fprintf(j.out, "  next    %s\n", l.NextStep)
		}
		if l.LastAssistantText != "" {
			fmt.Fprintf(j.out, "  last    %s\n", l.LastAssistantText)
		}
	}
	fmt.Fprintf(j.out, "\nlast %d events:\n", len(evs))
	for _, e := range evs {
		fmt.Fprintf(j.out, "  %s  %-18s %s\n", e.At.Local().Format("2006-01-02 15:04:05"), e.Kind, e.Detail)
	}
	return nil
}

func (j *jobCmd) logs(ctx context.Context, c *api.Client, pos []string) error {
	id, err := oneID(pos)
	if err != nil {
		return err
	}
	if j.lines < 1 {
		return usageError("-n must be at least 1")
	}
	s, err := c.Logs(ctx, id, j.lines)
	if err != nil {
		return err
	}
	_, err = io.WriteString(j.out, s)
	return err
}

func (j *jobCmd) tree(ctx context.Context, c *api.Client, pos []string) error {
	id, err := oneID(pos)
	if err != nil {
		return err
	}
	t, err := c.Tree(ctx, id)
	if err != nil {
		return err
	}
	printTree(j.out, t, "", "")
	return nil
}

func printTree(w io.Writer, n api.TreeNode, prefix, childPrefix string) {
	fmt.Fprintf(w, "%s%s [%s]\n", prefix, n.Job.ID, n.Job.State)
	for i, k := range n.Children {
		if i == len(n.Children)-1 {
			printTree(w, k, childPrefix+"└─ ", childPrefix+"   ")
		} else {
			printTree(w, k, childPrefix+"├─ ", childPrefix+"│  ")
		}
	}
}

func (j *jobCmd) action(ctx context.Context, c *api.Client, verb string, pos []string) error {
	id, err := oneID(pos)
	if err != nil {
		return err
	}
	var v api.JobView
	switch verb {
	case "pause":
		v, err = c.Pause(ctx, id, j.reason)
	case "resume":
		v, err = c.Resume(ctx, id)
	case "kill":
		v, err = c.Kill(ctx, id, j.reason)
	case "retry":
		v, err = c.Retry(ctx, id)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(j.out, "%s: %s\n", v.ID, v.State)
	return nil
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
