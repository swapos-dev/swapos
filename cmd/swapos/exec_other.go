//go:build !linux

package main

import "errors"

func fchdirAndClose(int) error {
	return errors.New("--chdir-fd is Linux-only; job_user is not supported here")
}

func execNoNewPrivs(string, []string, []string) error {
	return errors.New("no_new_privs is Linux-only; job_user is not supported here")
}
