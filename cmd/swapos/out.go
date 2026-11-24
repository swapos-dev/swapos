package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/swapos-dev/swapos/internal/outstore"
)

func init() {
	register("out", "tool-output sandbox: swapos out <list|show|search>", runOut)
	outstore.Register()
}

const outUsage = "usage: swapos out list [-n N] | show <handle> [--lines A:B] | search [<handle>] <query> [-n N]"

func runOut(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, outUsage)
		return 2
	}
	sub := args[0]
	pos, n, lines, err := parseOutArgs(args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos out:", err)
		return 2
	}
	switch sub {
	case "list", "show", "search":
	default:
		fmt.Fprintln(os.Stderr, "swapos out: unknown subcommand", sub)
		fmt.Fprintln(os.Stderr, outUsage)
		return 2
	}
	from, to := 1, math.MaxInt
	if lines != "" {
		if from, to, err = parseRange(lines); err != nil {
			fmt.Fprintln(os.Stderr, "swapos out:", err)
			return 2
		}
	}
	if sub == "show" && len(pos) != 1 || sub == "search" && len(pos) == 0 {
		fmt.Fprintln(os.Stderr, outUsage)
		return 2
	}

	path, err := outstore.DefaultPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos out:", err)
		return 1
	}
	st, err := outstore.Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "swapos out:", err)
		return 1
	}
	defer st.Close()
	ctx := context.Background()

	fail := func(err error) int {
		if errors.Is(err, outstore.ErrNotFound) {
			fmt.Fprintln(os.Stderr, "swapos out: unknown handle")
		} else {
			fmt.Fprintln(os.Stderr, "swapos out:", err)
		}
		return 1
	}

	switch sub {
	case "list":
		recs, err := st.List(ctx, n)
		if err != nil {
			return fail(err)
		}
		for _, r := range recs {
			cmd := strings.Join(strings.Fields(r.Command), " ")
			if len(cmd) > 60 {
				cmd = cmd[:60] + "…"
			}
			fmt.Printf("%s  %s  %-6s %6d lines %9d bytes  %s\n",
				r.Handle, r.CreatedAt.Local().Format("2006-01-02 15:04"), r.Stream, r.Lines, r.Bytes, cmd)
		}
	case "show":
		text, err := st.Lines(ctx, pos[0], from, to)
		if err != nil {
			return fail(err)
		}
		if text != "" {
			fmt.Println(text)
		}
	case "search":
		handle := ""
		if len(pos) >= 2 && strings.HasPrefix(pos[0], "out_") {
			handle, pos = pos[0], pos[1:]
			if _, err := st.Get(ctx, handle); err != nil {
				return fail(err)
			}
		}
		hits, err := st.Search(ctx, handle, strings.Join(pos, " "), n)
		if err != nil {
			return fail(err)
		}
		if len(hits) == 0 {
			fmt.Println("no matches")
		}
		for _, h := range hits {
			fmt.Printf("%s lines %d-%d: %s\n", h.Handle, h.FirstLine, h.LastLine,
				strings.Join(strings.Fields(h.Snippet), " "))
		}
	}
	return 0
}

func parseRange(s string) (from, to int, err error) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, errors.New("--lines wants A:B")
	}
	from, to = 1, math.MaxInt
	if a != "" {
		if from, err = strconv.Atoi(a); err != nil {
			return 0, 0, errors.New("--lines wants A:B")
		}
	}
	if b != "" {
		if to, err = strconv.Atoi(b); err != nil {
			return 0, 0, errors.New("--lines wants A:B")
		}
	}
	return from, to, nil
}

// parseOutArgs pulls -n and --lines out of args wherever they stand.
func parseOutArgs(args []string) (pos []string, n int, lines string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-n":
			if i+1 >= len(args) {
				return nil, 0, "", errors.New("-n needs a value")
			}
			i++
			if n, err = strconv.Atoi(args[i]); err != nil {
				return nil, 0, "", fmt.Errorf("bad -n value %q", args[i])
			}
		case a == "--lines":
			if i+1 >= len(args) {
				return nil, 0, "", errors.New("--lines needs a value")
			}
			i++
			lines = args[i]
		case strings.HasPrefix(a, "--lines="):
			lines = strings.TrimPrefix(a, "--lines=")
		default:
			pos = append(pos, a)
		}
	}
	return pos, n, lines, nil
}
