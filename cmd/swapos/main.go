// Command swapos is the SwapOS command-line client.
package main

import (
	"fmt"
	"os"

	"github.com/swapos-dev/swapos/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version.String("swapos"))
		return
	}
	fmt.Fprintln(os.Stderr, "usage: swapos version\n\nSwapOS is pre-alpha; no other commands exist yet.")
	os.Exit(2)
}
