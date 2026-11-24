package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/swapos-dev/swapos/internal/hook"
	"github.com/swapos-dev/swapos/internal/policy"
)

// `swapos hook pretooluse` evaluates policies; `swapos policy check|test` lets a
// human validate and dry-run them (docs/policies.md).
func init() {
	policy.Register()
	register("policy", "policy gates: swapos policy <check|test>", runPolicy)
}

func runPolicy(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: swapos policy check | swapos policy test --tool NAME --input JSON [--cwd DIR]\n"+
			"       swapos policy test [--project DIR] [--model M] [--long] [--json]   (account policy dry run)")
		return 2
	}
	switch args[0] {
	case "check":
		return policyCheck(args[1:])
	case "test":
		// --tool/--input/--cwd: the tool-call gate; otherwise the account policy.
		if policyTestKind(args[1:]) {
			return policyTest(args[1:])
		}
		return accountPolicyTest(args[1:], os.Stdout, os.Stderr)
	}
	fmt.Fprintf(os.Stderr, "swapos policy: unknown subcommand %q\n", args[0])
	return 2
}

func policyCheck(args []string) int {
	fs := flag.NewFlagSet("policy check", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "hook working directory (default: current directory)")
	if fs.Parse(args) != nil {
		return 2
	}
	dir, err := workDir(*cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos policy:", err)
		return 1
	}
	set, err := policy.Load(dir)
	for _, r := range set.Rules {
		fmt.Printf("%-6s %-28s tools=%s  [%s] %s\n", r.Decision, r.ID, strings.Join(r.Tools, ","), r.Layer, r.Source)
	}
	if err != nil {
		for _, e := range strings.Split(err.Error(), "; ") {
			fmt.Fprintln(os.Stderr, "error:", e)
		}
		return 1
	}
	fmt.Printf("%d rule(s), no errors\n", len(set.Rules))
	return 0
}

func policyTest(args []string) int {
	fs := flag.NewFlagSet("policy test", flag.ContinueOnError)
	tool := fs.String("tool", "", "tool name, e.g. Bash")
	input := fs.String("input", "{}", "tool_input as JSON")
	cwd := fs.String("cwd", "", "hook working directory (default: current directory)")
	if fs.Parse(args) != nil {
		return 2
	}
	if *tool == "" || !json.Valid([]byte(*input)) {
		fmt.Fprintln(os.Stderr, "usage: swapos policy test --tool NAME --input JSON [--cwd DIR]")
		return 2
	}
	dir, err := workDir(*cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos policy:", err)
		return 1
	}
	set, err := policy.Load(dir)
	if err != nil {
		// The hook would answer "ask" here; say so instead of evaluating partial rules.
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Println("decision: ask (policies could not be loaded; the hook fails to ask)")
		return 1
	}
	res, err := policy.Evaluate(set.Rules, policy.Request{Tool: *tool, Input: json.RawMessage(*input), Cwd: dir})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Println("decision: ask (evaluation failed; the hook fails to ask)")
		return 1
	}
	d := res.Decision
	if d == hook.DecisionNone {
		d = "none (no rule matched; Claude Code's own permissions apply)"
	}
	fmt.Println("decision:", d)
	if r := res.Reason(); r != "" {
		fmt.Println("reason:  ", r)
	}
	for _, m := range res.Matches {
		fmt.Printf("matched:  %s (%s) %s\n", m.ID, m.Decision, m.Source)
	}
	return 0
}

func workDir(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	return os.Getwd()
}
