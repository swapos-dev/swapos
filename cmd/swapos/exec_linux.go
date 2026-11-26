//go:build linux

package main

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
)

const (
	prSetNoNewPrivs = 38 // PR_SET_NO_NEW_PRIVS
	prGetNoNewPrivs = 39 // PR_GET_NO_NEW_PRIVS
)

// fchdirAndClose changes the working directory to the directory open as fd and
// closes fd, so the agent does not inherit it.
func fchdirAndClose(fd int) error {
	if err := syscall.Fchdir(fd); err != nil {
		return fmt.Errorf("fchdir(%d): %w", fd, err)
	}
	if err := syscall.Close(fd); err != nil {
		return fmt.Errorf("close(%d): %w", fd, err)
	}
	return nil
}

// execNoNewPrivs sets PR_SET_NO_NEW_PRIVS on this thread, checks it, and execs.
// no_new_privs is a per-task flag: the thread that sets it must be the thread
// that calls execve, hence LockOSThread.
func execNoNewPrivs(path string, argv, env []string) error {
	runtime.LockOSThread()
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", e)
	}
	v, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetNoNewPrivs, 0, 0, 0, 0, 0)
	if e != 0 {
		return fmt.Errorf("prctl(PR_GET_NO_NEW_PRIVS): %w", e)
	}
	if v != 1 {
		return errors.New("no_new_privs is not set after prctl")
	}
	return fmt.Errorf("exec %s: %w", path, syscall.Exec(path, argv, env))
}
