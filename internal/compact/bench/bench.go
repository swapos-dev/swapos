// Package bench is the offline benchmark that gates the compaction rules
// (ARCHITECTURE.md §7). It replaces task pass rate with fact retention: every
// corpus case lists facts a model would need to solve the task, and a rule set
// passes only if every fact is still present in the compacted output. No model
// is called and nothing leaves the machine.
package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/swapos-dev/swapos/internal/compact"
)

// gateMaxLines is the line cap used by the gate. It matches the cap the tool
// output sandbox applies, so the gate measures what a model actually sees.
const gateMaxLines = 200

// Case is one corpus entry: a raw tool output and the facts that must survive.
type Case struct {
	Name  string
	Text  string
	Facts []string
}

// CaseResult is the outcome of one case under one rule set.
type CaseResult struct {
	Case      string
	OrigBytes int
	OutBytes  int
	Reduction float64 // 1 - OutBytes/OrigBytes, 0 for an empty input
	Missing   []string
}

// RuleResult is the outcome of one rule set (the full chain or a single rule)
// over the whole corpus.
type RuleResult struct {
	Rule          string
	Cases         []CaseResult
	FactsKept     int
	FactsTotal    int
	MeanReduction float64
	Pass          bool // true when no fact is missing
}

// Load reads every <case>.txt in dir together with its <case>.facts file. The
// facts file has one fact per line; blank lines and lines starting with '#'
// are ignored. Cases are returned sorted by name.
func Load(dir string) ([]Case, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var cases []Case
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".txt")
		if e.IsDir() || !ok {
			continue
		}
		text, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(filepath.Join(dir, name+".facts"))
		if err != nil {
			return nil, fmt.Errorf("case %s: %w", name, err)
		}
		facts := ParseFacts(string(raw))
		if len(facts) == 0 {
			return nil, fmt.Errorf("case %s: no facts", name)
		}
		cases = append(cases, Case{Name: name, Text: string(text), Facts: facts})
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no corpus cases in %s", dir)
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].Name < cases[j].Name })
	return cases, nil
}

// ParseFacts parses the body of a .facts file.
func ParseFacts(s string) []string {
	var facts []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimRight(l, "\r")
		if strings.TrimSpace(l) == "" || strings.HasPrefix(l, "#") {
			continue
		}
		facts = append(facts, l)
	}
	return facts
}

// Run compacts every case with rules and reports which facts are missing from
// the output. A fact counts as kept when it occurs verbatim in the output.
func Run(cases []Case, rules []compact.Rule, opt compact.Options) []CaseResult {
	out := make([]CaseResult, 0, len(cases))
	for _, c := range cases {
		res := compact.Compact(c.Text, rules, opt)
		var missing []string
		for _, f := range c.Facts {
			if !strings.Contains(res.Text, f) {
				missing = append(missing, f)
			}
		}
		cr := CaseResult{Case: c.Name, OrigBytes: res.OrigBytes, OutBytes: res.OutBytes, Missing: missing}
		if res.OrigBytes > 0 {
			cr.Reduction = 1 - float64(res.OutBytes)/float64(res.OrigBytes)
		}
		out = append(out, cr)
	}
	return out
}

// summarize folds per-case results into a RuleResult.
func summarize(rule string, cases []Case, results []CaseResult) RuleResult {
	rr := RuleResult{Rule: rule, Cases: results}
	for _, c := range cases {
		rr.FactsTotal += len(c.Facts)
	}
	missing := 0
	var sum float64
	for _, r := range results {
		missing += len(r.Missing)
		sum += r.Reduction
	}
	rr.FactsKept = rr.FactsTotal - missing
	if len(results) > 0 {
		rr.MeanReduction = sum / float64(len(results))
	}
	rr.Pass = len(results) > 0 && missing == 0
	return rr
}

// Gate runs the full default chain and each default rule alone over cases,
// with the gate line cap. all is the chain; perRule has one entry per rule in
// compact.Default order.
func Gate(cases []Case) (all RuleResult, perRule []RuleResult) {
	opt := compact.Options{MaxLines: gateMaxLines}
	all = summarize("default (chain)", cases, Run(cases, compact.Default(), opt))
	for _, r := range compact.Default() {
		res := Run(cases, []compact.Rule{r}, opt)
		perRule = append(perRule, summarize(r.Name(), cases, res))
	}
	return all, perRule
}

// Markdown renders the gate report: one row per rule set, the per-case
// reduction of the full chain, and the list of missing facts if any.
func Markdown(all RuleResult, perRule []RuleResult) string {
	var b strings.Builder
	b.WriteString("| Rule | Facts kept | Mean reduction | Pass |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, r := range append([]RuleResult{all}, perRule...) {
		fmt.Fprintf(&b, "| %s | %d/%d | %.1f%% | %s |\n", r.Rule, r.FactsKept, r.FactsTotal, 100*r.MeanReduction, passWord(r.Pass))
	}

	b.WriteString("\n| Case | Bytes in | Bytes out | Reduction | Missing |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, c := range all.Cases {
		fmt.Fprintf(&b, "| %s | %d | %d | %.1f%% | %d |\n", c.Case, c.OrigBytes, c.OutBytes, 100*c.Reduction, len(c.Missing))
	}

	var miss []string
	for _, r := range append([]RuleResult{all}, perRule...) {
		for _, c := range r.Cases {
			for _, f := range c.Missing {
				miss = append(miss, fmt.Sprintf("- %s, case `%s`: `%s`", r.Rule, c.Case, f))
			}
		}
	}
	if len(miss) > 0 {
		b.WriteString("\nMissing facts:\n\n")
		b.WriteString(strings.Join(miss, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

func passWord(ok bool) string {
	if ok {
		return "pass"
	}
	return "FAIL"
}
