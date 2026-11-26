package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// `swapos __exec -- <argv>` is the re-exec helper of ADR-0014 §1: swaposd starts
// every job-user agent through it. It sets no_new_privs (Go's SysProcAttr has no
// field for it) and then execve()s the agent in place, so the agent is the
// process swaposd started and the flag is inherited by its whole tree.
//
// It is not a user command: the name starts with "__" and usage hides it.
func init() {
	register("__exec", "(internal) set no_new_privs, then exec the agent", runExec)
}

func runExec(args []string) int {
	// --chdir-fd N: change into the directory open as fd N (the daemon's verified
	// working directory), close it, then continue. Fail closed.
	if len(args) >= 2 && args[0] == "--chdir-fd" {
		fd, err := strconv.Atoi(args[1])
		if err != nil || fd < 3 {
			fmt.Fprintln(os.Stderr, "swapos __exec: --chdir-fd needs a descriptor number of 3 or more")
			return 2
		}
		if err := fchdirAndClose(fd); err != nil {
			fmt.Fprintf(os.Stderr, "swapos __exec: %v\n", err)
			return 126
		}
		args = args[2:]
	}
	if len(args) == 0 || args[0] != "--" || len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: swapos __exec [--chdir-fd N] -- <command> [args...]")
		return 2
	}
	argv := args[1:]
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "swapos __exec: %v\n", err)
		return 127
	}
	if strings.ContainsRune(path, 0) {
		return 2
	}
	// Fail closed: if the flag cannot be set or read back, the agent does not run.
	if err := execNoNewPrivs(path, argv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "swapos __exec: %v\n", err)
		return 126
	}
	return 0 // not reached: a successful exec replaces this process
}
