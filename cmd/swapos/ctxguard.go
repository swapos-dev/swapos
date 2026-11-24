package main

import "github.com/swapos-dev/swapos/internal/ctxguard"

// The context guard adds a PostToolUse handler to `swapos hook posttooluse`
// (docs/context-guard.md); it has no command of its own.
func init() {
	ctxguard.Register()
}
