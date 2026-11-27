package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/mcp"
	"github.com/swapos-dev/swapos/internal/version"
)

// `swapos mcp` is the MCP server of the job tools (ADR-0015, docs/mcp.md).
func init() {
	register("mcp", "MCP server on stdio with the job tools, for agents",
		func(args []string) int { return runMCP(args, os.Stdin, os.Stdout, os.Stderr) })
}

const mcpUsage = `usage:
  swapos mcp [--socket PATH]     (default: $SWAPOS_SOCKET, else the daemon's default socket)

Speaks the Model Context Protocol on stdin and stdout.`

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, mcpUsage) }
	socket := fs.String("socket", "", "daemon socket path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "swapos mcp: unexpected argument %q\n\n%s\n", fs.Arg(0), mcpUsage)
		return 2
	}
	// Inside a job the default socket (the admin socket) is never assumed.
	if *socket == "" && os.Getenv("SWAPOS_SOCKET") == "" && os.Getenv(claude.JobIDEnv) != "" {
		fmt.Fprintln(stderr, "swapos mcp: running inside a job without SWAPOS_SOCKET")
		return 1
	}
	c := api.NewClient(socketPath(*socket))
	defer c.Close()
	if err := mcp.New(c, version.Version).Serve(context.Background(), stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "swapos mcp: %v\n", err)
		return 1
	}
	return 0
}
