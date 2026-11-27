package main

import (
	"os"

	"github.com/swapos-dev/swapos/internal/firstboot"
)

func init() {
	register("init", "first-boot setup: data volume, admin user and SSH keys (root)", func(args []string) int {
		return firstboot.Main(args, os.Stdin, os.Stdout, os.Stderr)
	})
}
