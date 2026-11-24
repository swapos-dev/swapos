package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/swapos-dev/swapos/internal/compact"
	"github.com/swapos-dev/swapos/internal/compact/bench"
)

// defaultCorpus is relative to the working directory, i.e. the repo root.
const defaultCorpus = "internal/compact/bench/corpus"

// `swapos compact [FILE|-]` compacts a file or stdin with the default rules;
// `swapos compact bench [--corpus DIR] [--json]` runs the offline gate.
func init() {
	register("compact", "compact [FILE|-] | compact bench [--corpus DIR] [--json]", runCompact)
}

func runCompact(args []string) int {
	if len(args) > 0 && args[0] == "bench" {
		return runCompactBench(args[1:])
	}
	return runCompactFile(args)
}

func runCompactFile(args []string) int {
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: swapos compact [FILE|-]")
		return 2
	}
	name := "-"
	if len(args) == 1 {
		name = args[0]
	}
	var data []byte
	var err error
	if name == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(name)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos compact:", err)
		return 1
	}
	res := compact.Compact(string(data), compact.Default(), compact.Options{MaxLines: 200})
	fmt.Fprint(os.Stdout, res.Text)
	fmt.Fprintf(os.Stderr, "swapos compact: %d -> %d bytes, %d -> %d lines, applied: %s\n",
		res.OrigBytes, res.OutBytes, res.OrigLines, res.OutLines, applied(res.Applied))
	return 0
}

func applied(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func runCompactBench(args []string) int {
	fs := flag.NewFlagSet("compact bench", flag.ContinueOnError)
	corpus := fs.String("corpus", defaultCorpus, "directory of <case>.txt and <case>.facts files")
	asJSON := fs.Bool("json", false, "print the report as JSON instead of Markdown")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: swapos compact bench [--corpus DIR] [--json]")
		return 2
	}
	cases, err := bench.Load(*corpus)
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos compact bench:", err)
		return 2
	}
	all, perRule := bench.Gate(cases)
	if *asJSON {
		out, err := json.MarshalIndent(struct {
			All     bench.RuleResult   `json:"all"`
			PerRule []bench.RuleResult `json:"per_rule"`
		}{all, perRule}, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "swapos compact bench:", err)
			return 1
		}
		fmt.Fprintln(os.Stdout, string(out))
	} else {
		fmt.Fprint(os.Stdout, bench.Markdown(all, perRule))
	}
	if !all.Pass {
		return 1
	}
	for _, r := range perRule {
		if !r.Pass {
			return 1
		}
	}
	return 0
}
