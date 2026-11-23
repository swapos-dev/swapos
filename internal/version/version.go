// Package version holds build metadata injected at link time.
package version

import "fmt"

// Set with -ldflags "-X github.com/swapos-dev/swapos/internal/version.Version=..."
var (
	Version = "0.0.0-dev"
	Commit  = "unknown"
)

// String returns a one-line description such as "swapos 0.1.0 (abc1234)".
func String(binary string) string {
	return fmt.Sprintf("%s %s (%s)", binary, Version, Commit)
}
