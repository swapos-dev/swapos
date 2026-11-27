// Command swaposd is the SwapOS control-plane daemon.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/swapos-dev/swapos/internal/daemon"
	"github.com/swapos-dev/swapos/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("swaposd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version and exit")
	configPath := fs.String("config", daemon.DefaultConfigPath, "path of the YAML config file")
	checkConfig := fs.Bool("check-config", false, "print the effective configuration and exit (0 = valid, 1 = invalid; with hooks.delivery managed it also checks the managed settings file)")
	printManaged := fs.Bool("print-managed-settings", false, "print the managed-settings.json the image installs for the configured hooks (ADR-0010) and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.String("swaposd"))
		return 0
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})

	if *printManaged {
		cfg, err := daemon.Load(*configPath, explicit)
		if err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		out, err := cfg.ManagedSettingsJSON()
		if err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		fmt.Fprintln(stdout, out)
		return 0
	}

	if *checkConfig {
		cfg, err := daemon.Load(*configPath, explicit)
		if err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		if err := cfg.VerifyManaged(); err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		// The same refusals as at start: swapos_binary and a managed MCP file.
		if _, err := cfg.MCPConfig(); err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		out, err := cfg.Effective()
		if err != nil {
			fmt.Fprintln(stderr, "swaposd:", err)
			return 1
		}
		stdout.Write(out)
		return 0
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))
	// The image smoke test waits for this line: keep it first, with this message.
	log.Info("starting", "version", version.Version, "commit", version.Commit)

	cfg, err := daemon.Load(*configPath, explicit)
	if err != nil {
		log.Error("error", "error", err.Error())
		return 1
	}
	if err := daemon.Run(ctx, cfg, log); err != nil {
		log.Error("error", "error", err.Error())
		return 1
	}
	log.Info("stopped")
	return 0
}
