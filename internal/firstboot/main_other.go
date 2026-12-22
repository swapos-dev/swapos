//go:build !linux

package firstboot

import (
	"fmt"
	"io"
)

// Main reports that "swapos init" needs Linux.
func Main(_ []string, _ io.Reader, _, stderr io.Writer) int {
	fmt.Fprintln(stderr, "swapos init: only Linux is supported")
	return 1
}
