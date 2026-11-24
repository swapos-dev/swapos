package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/swapos-dev/swapos/internal/adapter/claudecode"
	"github.com/swapos-dev/swapos/internal/skill"
)

// `swapos skill list|render`: resolve skills from the layered search path and render
// them for Claude Code (docs/skills.md).
func init() {
	register("skill", "skills: swapos skill <list|render> [--dir DIR]", func(args []string) int {
		return runSkill(args, os.Stdout, os.Stderr)
	})
}

func runSkill(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "list" && args[0] != "render") {
		fmt.Fprintln(stderr, "usage: swapos skill <list|render> [--dir DIR] [--dry-run]")
		return 2
	}
	fs := flag.NewFlagSet("skill "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "project directory")
	dry := fs.Bool("dry-run", false, "print the plan, write nothing (render only)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *dry && args[0] != "render" {
		fmt.Fprintln(stderr, "swapos skill: --dry-run only applies to render")
		return 2
	}
	projectDir, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintln(stderr, "swapos skill:", err)
		return 1
	}
	skills, err := skill.Resolve(skill.DefaultLayers(projectDir, os.Getenv))
	if err != nil {
		fmt.Fprintln(stderr, "swapos skill:", err)
		return 1
	}

	if args[0] == "list" {
		tw := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tVERSION\tLAYER\tOVERRIDES")
		for _, s := range skills {
			ov := s.Overrides
			if ov == "" {
				ov = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.ID, s.Version, s.Layer, ov)
		}
		tw.Flush()
		return 0
	}

	opt, err := claudecode.LoadState(projectDir)
	if err != nil {
		fmt.Fprintln(stderr, "swapos skill:", err)
		return 1
	}
	plan, err := claudecode.Render(skills, projectDir, opt)
	if err != nil {
		fmt.Fprintln(stderr, "swapos skill:", err)
		return 1
	}
	if *dry {
		for _, w := range plan.Writes {
			fmt.Fprintf(stdout, "write  %s (%d bytes)\n", w.Path, len(w.Content))
		}
		for _, r := range plan.Removes {
			fmt.Fprintf(stdout, "remove %s\n", r)
		}
		return 0
	}
	if err := claudecode.Apply(plan, projectDir); err != nil {
		fmt.Fprintln(stderr, "swapos skill:", err)
		return 1
	}
	fmt.Fprintf(stdout, "rendered %d skill(s): %d file(s) written, %d removed\n", len(skills), len(plan.Writes), len(plan.Removes))
	return 0
}
