//go:build !linux

package main

import "errors"

func execNoNewPrivs(string, []string, []string) error {
	return errors.New("no_new_privs is Linux-only; job_user is not supported here")
}
