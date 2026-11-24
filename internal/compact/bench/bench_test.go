package bench

import (
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/report.golden")

const goldenPath = "testdata/report.golden"

// TestGate fails if any rule, alone or as part of the default chain, loses a
// fact from the corpus. The Markdown report is compared with a golden file so
// that a change in reduction shows up in review (go test -update rewrites it).
func TestGate(t *testing.T) {
	cases, err := Load("corpus")
	if err != nil {
		t.Fatal(err)
	}
	all, perRule := Gate(cases)
	md := Markdown(all, perRule)
	t.Log("\n" + md)

	if *update {
		if err := os.WriteFile(goldenPath, []byte(md), 0o644); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(goldenPath); err != nil {
		t.Fatalf("%v (run go test -update)", err)
	} else if md != string(want) {
		t.Errorf("report differs from %s (run go test -update if the change is intended)\n--- got ---\n%s", goldenPath, md)
	}

	// The gate is hard: a rule (alone or in the default chain) that loses a fact fails the build.
	var failing []string
	for _, r := range append([]RuleResult{all}, perRule...) {
		if !r.Pass {
			failing = append(failing, r.Rule)
		}
	}
	if len(failing) > 0 {
		for _, r := range append([]RuleResult{all}, perRule...) {
			for _, c := range r.Cases {
				for _, f := range c.Missing {
					t.Logf("rule %s loses fact %q in case %s", r.Rule, f, c.Case)
				}
			}
		}
		t.Errorf("compaction gate failing for %v", failing)
	}
}

func TestParseFacts(t *testing.T) {
	got := ParseFacts("# comment\n\nfirst fact\r\n  indented fact\n#last\n")
	want := []string{"first fact", "  indented fact"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ParseFacts = %q, want %q", got, want)
	}
}
