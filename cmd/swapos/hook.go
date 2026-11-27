package main

import (
	"context"
	"fmt"
	"os"

	"github.com/swapos-dev/swapos/internal/hook"
)

// `swapos hook <event>`: the single entrypoint agents call for every hook (ADR-0009).
// Features register handlers with hook.Register from their own init functions.
func init() {
	register("hook", "agent hook entrypoint: swapos hook <pretooluse|posttooluse|userpromptsubmit>", func(args []string) int {
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: swapos hook <event>")
			return 2
		}
		if err := hook.Run(context.Background(), args[0], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "swapos hook:", err)
		}
		return 0 // ADR-0009 §5: never block an agent by exit code
	})
}
